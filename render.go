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
	Example   *foundDoc  // nil when none was found
	Claim     bool       // Example is a claim, so its composite gets a generated name
	Label     string     // example file, for the report
	Observed  []foundDoc // composed resources that already exist
	Functions []foundDoc
	Missing   []string // functions the Composition references but no Function document defines
	Notes     []string
}

type renderPlan struct {
	Jobs     []renderJob
	Required []foundDoc // EnvironmentConfigs and every other resource found: what functions may look up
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
	var comps, funcs, envs, others, examples []foundDoc
	claims := map[string]string{}   // "group/ClaimKind" -> composite kind, from XRDs
	defaults := map[string]string{} // "group/Kind" -> the Composition used when none is named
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
				for _, field := range []string{"enforcedCompositionRef", "defaultCompositionRef"} {
					if n, _, _ := unstructured.NestedString(u.Object, "spec", field, "name"); n != "" && defaults[group+"/"+xr] == "" {
						defaults[group+"/"+xr] = n
					}
				}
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

	examples = others
	if opts.Claims != "" {
		examples = nil
		for _, file := range yamlFiles(opts.Claims, opts) {
			examples = append(examples, readDocs(file)...)
		}
		others = append(others, examples...)
	}

	var plan renderPlan
	if envFile != "" {
		plan.Required = readDocs(envFile)
	} else {
		seen := map[string]bool{}
		for _, e := range envs {
			n := e.obj().GetName()
			if seen[n] {
				continue
			}
			seen[n] = true
			plan.Required = append(plan.Required, e)
		}
	}
	// Every other resource in the tree can be looked up by the functions
	// (function-extra-resources, guards), so pass them all.
	for _, o := range others {
		if o.obj().GetKind() != "Secret" && o.obj().GetName() != "" {
			plan.Required = append(plan.Required, o)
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

	// How many Compositions serve each composite type, for pairing examples
	// that name no Composition.
	serving := map[string]int{}
	for _, c := range comps {
		api, _, _ := unstructured.NestedString(c.Doc, "spec", "compositeTypeRef", "apiVersion")
		kind, _, _ := unstructured.NestedString(c.Doc, "spec", "compositeTypeRef", "kind")
		serving[apiGroup(api)+"/"+kind]++
	}

	for _, c := range comps {
		u := c.obj()
		skipped := skippedSteps(c, ex)
		needs := opts.RenderAll
		for _, fn := range skipped {
			if composes(fn) {
				needs = true
			}
		}
		if !needs {
			continue
		}
		base := renderJob{Comp: c, Name: u.GetName()}
		for _, fn := range pipelineFunctions(u) {
			if f, ok := funcByName[fn]; ok {
				base.Functions = append(base.Functions, f)
			} else {
				base.Missing = append(base.Missing, fn)
			}
		}
		typeAPI, _, _ := unstructured.NestedString(u.Object, "spec", "compositeTypeRef", "apiVersion")
		typeKind, _, _ := unstructured.NestedString(u.Object, "spec", "compositeTypeRef", "kind")
		group := apiGroup(typeAPI)
		labels := u.GetLabels()
		paired := 0
		for _, o := range examples {
			ou := o.obj()
			if apiGroup(ou.GetAPIVersion()) != group {
				continue
			}
			if ou.GetKind() != typeKind && claims[group+"/"+ou.GetKind()] != typeKind {
				continue
			}
			note := ""
			ref, _, _ := unstructured.NestedString(ou.Object, "spec", "compositionRef", "name")
			if ref == "" { // a claim carries it under spec.crossplane
				ref, _, _ = unstructured.NestedString(ou.Object, "spec", "crossplane", "compositionRef", "name")
			}
			if ref != "" {
				if ref != u.GetName() {
					continue
				}
			} else if sel, found, _ := unstructured.NestedStringMap(ou.Object, "spec", "compositionSelector", "matchLabels"); found && len(sel) > 0 {
				ok := true
				for k, v := range sel {
					if labels[k] != v {
						ok = false
					}
				}
				if !ok {
					continue
				}
			} else if d := defaults[group+"/"+typeKind]; opts.RenderAll && d != "" {
				if d != u.GetName() {
					continue
				}
			} else if serving[group+"/"+typeKind] > 1 {
				note = o.File + " names no Composition (compositionRef or compositionSelector), so it is rendered with each one"
			}
			job := base
			ex := o
			job.Example = &ex
			job.Label = o.File
			job.Claim = ou.GetKind() != typeKind
			if note != "" {
				job.Notes = append(job.Notes, note)
			}
			plan.Jobs = append(plan.Jobs, job)
			paired++
		}
		if paired == 0 && !(opts.RenderAll && opts.Claims != "") {
			plan.Jobs = append(plan.Jobs, base)
		}
	}
	return plan
}

func sameObject(a, b *unstructured.Unstructured) bool {
	return a.GetAPIVersion() == b.GetAPIVersion() && a.GetKind() == b.GetKind() && a.GetNamespace() == b.GetNamespace() && a.GetName() == b.GetName()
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
	if len(plan.Required) > 0 {
		// The example is in the tree too. In a render with a UID (amnesia) it has to
		// go: the required copy would win, without the UID and the resources it owns.
		required := plan.Required
		if x := job.Example.obj(); x.GetUID() != "" {
			required = slices.DeleteFunc(slices.Clone(required), func(d foundDoc) bool { return sameObject(d.obj(), x) })
		}
		if err := writeDocs(env, required); err != nil {
			return nil, err
		}
		args = append(args, "-e", env)
	}
	if len(job.Observed) > 0 {
		obs := filepath.Join(dir, "observed.yaml")
		if err := writeDocs(obs, job.Observed); err != nil {
			return nil, err
		}
		args = append(args, "-o", obs)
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
	ignored := lintIgnored // planRenders walks the tree again; do not count its skips twice
	plan := planRenders(dir, opts, ex, envFile)
	lintIgnored = ignored
	out := make([]renderOutcome, len(plan.Jobs))
	err := renderJobs(plan, "--render", progress, func(i int, raw []byte, err error) {
		job := plan.Jobs[i]
		o := renderOutcome{Job: job, Err: err}
		if err == nil {
			// The label is the Composition's file, so findings group under it.
			f, _, lerr := lintStream(job.Comp.File, bytes.NewReader(raw), ex)
			if lerr != nil {
				o.Err = lerr
			}
			for k := range f {
				f[k].Comp = job.Name
				f[k].Via = job.Label
			}
			o.Findings = f
		}
		out[i] = o
	})
	if err != nil {
		return nil, plan, err
	}
	return out, plan, nil
}

// renderJobs renders every job of the plan, four at a time, and hands each
// result to done, which runs in parallel for different jobs. A job without an
// example gets errNoExample. what names the caller in error messages.
func renderJobs(plan renderPlan, what string, progress io.Writer, done func(i int, raw []byte, err error)) error {
	var todo []int
	for i, j := range plan.Jobs {
		if j.Example != nil {
			todo = append(todo, i)
		} else {
			done(i, nil, errNoExample)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	if _, err := exec.LookPath("crossplane"); err != nil {
		return errors.New(what + " needs the crossplane CLI (https://docs.crossplane.io/latest/cli/) and a running Docker; neither crossplane was found on PATH")
	}
	tmp, err := os.MkdirTemp("", "xdoc-render")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	host := dockerHost()
	if err := dockerCheck(host); err != nil {
		return err
	}
	fmt.Fprintf(progress, "rendering %d example(s), 4 at a time (needs Docker; the first run pulls the function images)\n", len(todo))
	tty := false
	if f, ok := progress.(*os.File); ok {
		tty = newStyle(f).on
	}
	finished := 0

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
			done(i, raw, err)
			mu.Lock()
			finished++
			if tty {
				fmt.Fprintf(progress, "\r  %d/%d rendered", finished, len(todo))
			}
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if tty {
		fmt.Fprintln(progress)
	}
	return nil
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
			k := f.Comp + "|" + f.Kind + "|" + f.Msg
			rk := k + "|" + f.Res
			if have[k] || have[rk] {
				continue
			}
			have[rk] = true
			findings = append(findings, f)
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

// dockerCheck is a variable so tests can run without Docker.
var dockerCheck = checkDocker

// checkDocker fails early, with a clear message, when Docker is not running.
func checkDocker(host string) error {
	if _, err := exec.LookPath("docker"); err != nil {
		return errors.New("--render needs Docker to run the Composition functions, and docker was not found on PATH")
	}
	cmd := exec.Command("docker", "info", "--format", "{{.ServerVersion}}")
	if host != "" {
		cmd.Env = append(os.Environ(), "DOCKER_HOST="+host)
	}
	if err := cmd.Run(); err != nil {
		return errors.New("--render needs Docker to run the Composition functions, but the Docker daemon is not reachable. Start Docker (or Colima) and try again")
	}
	return nil
}
