package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

// foundDoc is one YAML document and where it came from.
type foundDoc struct {
	File string
	Doc  map[string]interface{}
}

func (d foundDoc) obj() *unstructured.Unstructured { return &unstructured.Unstructured{Object: d.Doc} }

// renderJob is one `crossplane render` run: a Composition, an example XR or
// claim for it, and the functions it needs.
type renderJob struct {
	Comp      foundDoc
	Name      string
	Example   *foundDoc // nil when none was found
	Functions []foundDoc
	Missing   []string // functions the Composition references but no Function document defines
	Notes     []string
}

type renderPlan struct {
	Jobs []renderJob
	Envs []foundDoc
}

func apiGroup(apiVersion string) string {
	g, _, ok := strings.Cut(apiVersion, "/")
	if !ok {
		return ""
	}
	return g
}

func readDocs(file string) []foundDoc {
	f, err := os.Open(file)
	if err != nil {
		return nil
	}
	defer f.Close()
	dec := k8syaml.NewYAMLOrJSONDecoder(f, 4096)
	var out []foundDoc
	for {
		var doc map[string]interface{}
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				return out
			}
			return out // not valid YAML (Helm template, for example): keep what was read
		}
		if len(doc) > 0 {
			out = append(out, foundDoc{file, doc})
		}
	}
}

func pipelineFunctions(comp *unstructured.Unstructured) []string {
	var out []string
	steps, _, _ := unstructured.NestedSlice(comp.Object, "spec", "pipeline")
	for _, s := range steps {
		step, _ := s.(map[string]interface{})
		if fn, _, _ := unstructured.NestedString(step, "functionRef", "name"); fn != "" && !slices.Contains(out, fn) {
			out = append(out, fn)
		}
	}
	return out
}

// planRenders reads every YAML file under dir and works out which
// Compositions need rendering (they have steps lint cannot read) and what to
// render each with. envFile, when set, replaces the discovered EnvironmentConfigs.
func planRenders(dir string, opts lintOptions, ex exceptions, envFile string) renderPlan {
	var comps, funcs, envs, others []foundDoc
	claims := map[string]string{} // "group/ClaimKind" -> composite kind, from XRDs
	for _, file := range yamlFiles(dir, opts) {
		for _, d := range readDocs(file) {
			u := d.obj()
			api, kind := u.GetAPIVersion(), u.GetKind()
			switch {
			case kind == "Composition" && strings.HasPrefix(api, "apiextensions.crossplane.io/"):
				comps = append(comps, d)
			case kind == "CompositeResourceDefinition" && strings.HasPrefix(api, "apiextensions.crossplane.io/"):
				group, _, _ := unstructured.NestedString(u.Object, "spec", "group")
				xr, _, _ := unstructured.NestedString(u.Object, "spec", "names", "kind")
				if ck, _, _ := unstructured.NestedString(u.Object, "spec", "claimNames", "kind"); ck != "" {
					claims[group+"/"+ck] = xr
				}
			case kind == "Function" && strings.HasPrefix(api, "pkg.crossplane.io/"):
				funcs = append(funcs, d)
			case kind == "EnvironmentConfig":
				envs = append(envs, d)
			default:
				others = append(others, d)
			}
		}
	}

	var plan renderPlan
	if envFile != "" {
		plan.Envs = readDocs(envFile)
	} else {
		seen := map[string]bool{}
		for _, e := range envs {
			n := e.obj().GetName()
			if seen[n] {
				continue
			}
			seen[n] = true
			plan.Envs = append(plan.Envs, e)
		}
	}
	funcByName := map[string]foundDoc{}
	for _, f := range funcs {
		if n := f.obj().GetName(); n != "" {
			if _, ok := funcByName[n]; !ok {
				funcByName[n] = f
			}
		}
	}

	for _, c := range comps {
		u := c.obj()
		skipped := skippedSteps(c, ex)
		needs := false
		for _, fn := range skipped {
			if composes(fn) {
				needs = true
			}
		}
		if !needs {
			continue
		}
		job := renderJob{Comp: c, Name: u.GetName()}
		for _, fn := range pipelineFunctions(u) {
			if f, ok := funcByName[fn]; ok {
				job.Functions = append(job.Functions, f)
			} else {
				job.Missing = append(job.Missing, fn)
			}
		}
		typeAPI, _, _ := unstructured.NestedString(u.Object, "spec", "compositeTypeRef", "apiVersion")
		typeKind, _, _ := unstructured.NestedString(u.Object, "spec", "compositeTypeRef", "kind")
		group := apiGroup(typeAPI)
		var examples []foundDoc
		for _, o := range others {
			ou := o.obj()
			if apiGroup(ou.GetAPIVersion()) != group {
				continue
			}
			if ou.GetKind() == typeKind || claims[group+"/"+ou.GetKind()] == typeKind {
				examples = append(examples, o)
			}
		}
		if len(examples) > 0 {
			job.Example = &examples[0]
			if len(examples) > 1 {
				job.Notes = append(job.Notes, fmt.Sprintf("%d examples found, used %s", len(examples), examples[0].File))
			}
		}
		plan.Jobs = append(plan.Jobs, job)
	}
	return plan
}

func writeDocs(path string, docs []foundDoc) error {
	var b bytes.Buffer
	for i, d := range docs {
		out, err := yaml.Marshal(d.Doc)
		if err != nil {
			return err
		}
		if i > 0 {
			b.WriteString("---\n")
		}
		b.Write(out)
	}
	return os.WriteFile(path, b.Bytes(), 0o600)
}

// dockerHost finds where Docker listens when DOCKER_HOST is not set, because
// crossplane render only looks at the default socket (Colima and Docker
// Desktop put it elsewhere).
func dockerHost() string {
	if os.Getenv("DOCKER_HOST") != "" {
		return ""
	}
	out, err := exec.Command("docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// renderOne runs crossplane render for a job and returns its output.
func renderOne(ctx context.Context, tmp string, plan renderPlan, job renderJob, dockerHost string) ([]byte, error) {
	if job.Example == nil {
		return nil, errors.New("no example")
	}
	dir, err := os.MkdirTemp(tmp, "job")
	if err != nil {
		return nil, err
	}
	xr, comp, fns, env := filepath.Join(dir, "xr.yaml"), filepath.Join(dir, "composition.yaml"), filepath.Join(dir, "functions.yaml"), filepath.Join(dir, "env.yaml")
	if err := writeDocs(xr, []foundDoc{*job.Example}); err != nil {
		return nil, err
	}
	if err := writeDocs(comp, []foundDoc{job.Comp}); err != nil {
		return nil, err
	}
	if err := writeDocs(fns, job.Functions); err != nil {
		return nil, err
	}
	args := []string{"render", xr, comp, fns}
	if len(plan.Envs) > 0 {
		if err := writeDocs(env, plan.Envs); err != nil {
			return nil, err
		}
		args = append(args, "-e", env)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "crossplane", args...)
	if dockerHost != "" {
		cmd.Env = append(os.Environ(), "DOCKER_HOST="+dockerHost)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if i := strings.LastIndex(msg, "\n"); i >= 0 {
			msg = strings.TrimSpace(msg[i+1:])
		}
		if msg == "" {
			msg = err.Error()
		}
		return nil, errors.New(msg)
	}
	return stdout.Bytes(), nil
}

// renderOutcome is what happened to one job.
type renderOutcome struct {
	Job      renderJob
	Err      error // nil when rendered
	Findings []lintFinding
}

// lintRender renders every Composition under dir that lint cannot read
// statically, four at a time, and lints the output. progress gets one line
// per finished job.
func lintRender(dir string, opts lintOptions, ex exceptions, envFile string, progress io.Writer) ([]renderOutcome, renderPlan, error) {
	plan := planRenders(dir, opts, ex, envFile)
	var todo []int
	for i, j := range plan.Jobs {
		if j.Example != nil {
			todo = append(todo, i)
		}
	}
	out := make([]renderOutcome, len(plan.Jobs))
	for i, j := range plan.Jobs {
		out[i].Job = j
		if j.Example == nil {
			out[i].Err = errNoExample
		}
	}
	if len(todo) == 0 {
		return out, plan, nil
	}
	if _, err := exec.LookPath("crossplane"); err != nil {
		return nil, plan, errors.New("--render needs the crossplane CLI (https://docs.crossplane.io/latest/cli/) and a running Docker; neither crossplane was found on PATH")
	}
	tmp, err := os.MkdirTemp("", "xdoc-render")
	if err != nil {
		return nil, plan, err
	}
	defer os.RemoveAll(tmp)
	host := dockerHost()
	fmt.Fprintf(progress, "rendering %d composition(s), 4 at a time (needs Docker; the first run pulls the function images)\n", len(todo))

	var wg sync.WaitGroup
	var mu sync.Mutex
	sem := make(chan struct{}, 4)
	for _, i := range todo {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			job := plan.Jobs[i]
			raw, err := renderOne(context.Background(), tmp, plan, job, host)
			// Parallel renders can race on Docker network names; try again.
			for try := 0; err != nil && try < 2; try++ {
				time.Sleep(time.Duration(1+try) * time.Second)
				raw, err = renderOne(context.Background(), tmp, plan, job, host)
			}
			o := renderOutcome{Job: job, Err: err}
			if err == nil {
				// The label is the Composition's file, so findings group under it.
				f, _, lerr := lintStream(job.Comp.File, bytes.NewReader(raw), ex)
				if lerr != nil {
					o.Err = lerr
				}
				for k := range f {
					f[k].Comp = job.Name
				}
				o.Findings = f
			}
			mu.Lock()
			out[i] = o
			state := "done"
			if o.Err != nil {
				state = "failed"
			}
			fmt.Fprintf(progress, "  %s: %s\n", state, job.Name)
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	return out, plan, nil
}

var errNoExample = errors.New("no example found")

// mergeRender adds the render findings to the static ones (leaving out those
// the static pass already reported) and removes the skipped steps of the
// Compositions that were rendered.
func mergeRender(static []lintFinding, skipped []string, outcomes []renderOutcome, ex exceptions) ([]lintFinding, []string) {
	have := map[string]bool{}
	for _, f := range static {
		have[f.Comp+"|"+f.Kind+"|"+f.Msg] = true
	}
	rendered := map[string]bool{}
	for _, o := range outcomes {
		if o.Err == nil {
			rendered[o.Job.Name] = true
		}
	}
	var findings []lintFinding
	for _, f := range static {
		// A template guess is moot once the Composition has been rendered.
		if f.Maybe && rendered[f.Comp] {
			continue
		}
		findings = append(findings, f)
	}
	var keep []string
	for _, s := range skipped {
		if strings.HasPrefix(s, fileSkip) {
			keep = append(keep, s)
		}
	}
	for _, o := range outcomes {
		if o.Err != nil {
			// Not rendered: its unreadable steps are still unchecked.
			keep = append(keep, skippedSteps(o.Job.Comp, ex)...)
			continue
		}
		for _, f := range o.Findings {
			if !have[f.Comp+"|"+f.Kind+"|"+f.Msg] {
				findings = append(findings, f)
			}
		}
	}
	return findings, keep
}

// skippedSteps lists the pipeline functions lint cannot read in a
// Composition, without counting its resources as checked.
func skippedSteps(c foundDoc, ex exceptions) []string {
	before := linted
	_, sk := lintComposition(c.File, *c.obj(), ex)
	linted = before
	return sk
}
