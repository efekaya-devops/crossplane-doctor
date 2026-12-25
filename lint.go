package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

const extNamePath = "metadata.annotations[crossplane.io/external-name]"

const notPinned = "crossplane.io/external-name is not pinned; a create that is slow to report back can leave it empty, the next reconcile creates again and the resource wedges with external-create-failed. Patch it from the same field that sets the name."

type idKind struct {
	Kind     string `json:"kind"`
	IDPrefix string `json:"idPrefix"`
	Why      string `json:"why"`
}

// exceptions is the --exceptions override file: entries listed here are
// checked instead of the identity dataset, for providers it does not cover.
type exceptions struct {
	Providers []struct {
		Group string   `json:"group"`
		Kinds []idKind `json:"kinds"`
	} `json:"providers"`
}

func loadExceptions(path string) (exceptions, error) {
	if path == "" {
		return exceptions{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return exceptions{}, err
	}
	var ex exceptions
	err = yaml.UnmarshalStrict(data, &ex)
	return ex, err
}

// lookup reports whether apiVersion belongs to a checked provider, and the
// exception entry for kind if there is one.
func (ex exceptions) lookup(apiVersion, kind string) (bool, *idKind) {
	if strings.HasSuffix(kind, "ProviderConfig") || strings.HasSuffix(kind, "ProviderConfigUsage") || kind == "StoreConfig" {
		return false, nil
	}
	group, _, _ := strings.Cut(apiVersion, "/")
	for _, p := range ex.Providers {
		if group != p.Group && !strings.HasSuffix(group, "."+p.Group) {
			continue
		}
		for i := range p.Kinds {
			if p.Kinds[i].Kind == kind {
				return true, &p.Kinds[i]
			}
		}
		return true, nil
	}
	return false, nil
}

type lintFinding struct {
	File, Where, Kind, Msg string
	// For the human report: where it is, and the finding in parts.
	Comp, Step, Res string
	Line            int    // line of the resource (or step) in File; 0 when unknown
	Via             string // the example a rendered resource came from
	Prob            *pinProblem
	Maybe           bool // a template was not analysed; check by hand
}

func (f lintFinding) String() string {
	return fmt.Sprintf("%s: %s (%s): %s", f.File, f.Where, f.Kind, f.Msg)
}

// fileSkip marks entries of lintPath's skipped list that are files that could
// not be parsed, not pipeline functions.
const fileSkip = "file: "

// linted counts the composed resources of known providers checked so far.
var linted int

// lintOptions says which files lintPathOpts leaves out.
type lintOptions struct {
	Exclude     []string // globs, matched against the path under the directory and each of its parts
	NoGitignore bool     // also check files that .gitignore lists
	RenderAll   bool     // planRenders: also the Compositions lint can read statically
	Claims      string   // planRenders: take the examples from this directory only
}

// lintIgnored counts the files left out by .gitignore or --exclude.
var lintIgnored int

// lintPath checks every YAML file under path ("-" reads stdin). skipped holds
// the function name of every pipeline step it could not check.
func lintPath(path string, ex exceptions) ([]lintFinding, []string, error) {
	return lintPathOpts(path, ex, lintOptions{})
}

func lintPathOpts(path string, ex exceptions, opts lintOptions) (findings []lintFinding, skipped []string, err error) {
	check := func(name string, r io.Reader) error {
		f, n, err := lintStream(name, r, ex)
		findings, skipped = append(findings, f...), append(skipped, n...)
		return err
	}
	if path == "-" {
		return findings, skipped, check("stdin", os.Stdin)
	}
	info, serr := os.Stat(path)
	if serr != nil {
		return nil, nil, serr
	}
	var files []string
	if info.IsDir() {
		files = yamlFiles(path, opts)
	} else {
		files = []string{path}
	}
	for _, p := range files {
		f, err := os.Open(p)
		if err != nil {
			return findings, skipped, err
		}
		cerr := check(p, f)
		f.Close()
		if cerr != nil {
			if !info.IsDir() {
				return findings, skipped, cerr
			}
			// Helm templates and other non-YAML files live next to
			// compositions; report them but keep going.
			skipped = append(skipped, fileSkip+cerr.Error())
		}
	}
	return findings, skipped, nil
}

// yamlFiles lists the .yaml/.yml files under dir. Inside a git work tree it
// leaves out what .gitignore lists (git ls-files), unless opts.NoGitignore.
func yamlFiles(dir string, opts lintOptions) []string {
	isYAML := func(p string) bool { ext := filepath.Ext(p); return ext == ".yaml" || ext == ".yml" }
	var rels []string
	gitOK := false
	if !opts.NoGitignore {
		if out, err := exec.Command("git", "-C", dir, "ls-files", "-co", "--exclude-standard", "-z", "--", ".").Output(); err == nil {
			gitOK = true
			for _, r := range strings.Split(string(out), "\x00") {
				if r != "" && isYAML(r) {
					rels = append(rels, r)
				}
			}
		}
	}
	all := func() []string { // every YAML file, ignoring .gitignore
		var out []string
		filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() && d.Name() == ".git" {
				return filepath.SkipDir
			}
			if !d.IsDir() && isYAML(p) {
				rel, _ := filepath.Rel(dir, p)
				out = append(out, rel)
			}
			return nil
		})
		return out
	}
	if !gitOK {
		rels = all()
	} else {
		lintIgnored += len(all()) - len(rels)
	}
	var files []string
	for _, r := range rels {
		if matchExclude(opts.Exclude, r) {
			lintIgnored++
			continue
		}
		files = append(files, filepath.Join(dir, r))
	}
	slices.Sort(files)
	return files
}

// matchExclude reports whether rel (a path under the linted directory) matches
// any glob, as a whole, by its file name, or through one of its directories.
func matchExclude(globs []string, rel string) bool {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for _, g := range globs {
		g = strings.TrimSuffix(filepath.ToSlash(g), "/")
		for i, part := range parts {
			if ok, _ := path.Match(g, strings.Join(parts[:i+1], "/")); ok {
				return true
			}
			if ok, _ := path.Match(g, part); ok {
				return true
			}
		}
	}
	return false
}

var (
	tmplAPIVersion = regexp.MustCompile(`(?m)^\s*apiVersion:\s*["']?([A-Za-z0-9.\-]+/[A-Za-z0-9]+)["']?\s*$`)
	tmplKind       = regexp.MustCompile(`(?m)^\s*kind:\s*["']?([A-Za-z0-9]+)["']?\s*$`)
)

// templateMaybes looks at a function-go-templating step's template text for
// managed resources of known kinds that never mention an external-name
// annotation. The template is not analysed, so these are possible problems.
func templateMaybes(file, comp, step string, input map[string]interface{}) []lintFinding {
	tmpl, _, _ := unstructured.NestedString(input, "inline", "template")
	if tmpl == "" {
		return nil
	}
	locs := tmplAPIVersion.FindAllStringSubmatchIndex(tmpl, -1)
	var out []lintFinding
	seen := map[string]bool{}
	for i, loc := range locs {
		end := len(tmpl)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		chunk := tmpl[loc[0]:end]
		km := tmplKind.FindStringSubmatch(chunk)
		if km == nil {
			continue
		}
		api := tmpl[loc[2]:loc[3]]
		rec, ok := lookupRecord(api, km[1])
		if !ok || !rec.Pinnable || rec.Identity == "provider-generated" || seen[api+km[1]] {
			continue
		}
		if strings.Contains(chunk, "crossplane.io/external-name") {
			continue
		}
		seen[api+km[1]] = true
		out = append(out, lintFinding{File: file, Kind: km[1], Comp: comp, Step: step, Maybe: true,
			Msg: fmt.Sprintf("%s in a go-templating step has no crossplane.io/external-name (template not analysed)", km[1])})
	}
	return out
}

func lintStream(file string, r io.Reader, ex exceptions) (findings []lintFinding, skipped []string, err error) {
	dec := k8syaml.NewYAMLOrJSONDecoder(r, 4096)
	for {
		var doc map[string]interface{}
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			return findings, skipped, nil
		} else if err != nil {
			return findings, skipped, fmt.Errorf("%s: %w", file, err)
		}
		if len(doc) == 0 {
			continue
		}
		if items, ok := doc["items"].([]interface{}); ok && strings.HasSuffix(fmt.Sprint(doc["kind"]), "List") {
			// kubectl get -o yaml wraps several objects in a List.
			for _, it := range items {
				if m, ok := it.(map[string]interface{}); ok {
					f, n := lintDoc(file, unstructured.Unstructured{Object: m}, ex)
					findings, skipped = append(findings, f...), append(skipped, n...)
				}
			}
			continue
		}
		f, n := lintDoc(file, unstructured.Unstructured{Object: doc}, ex)
		findings, skipped = append(findings, f...), append(skipped, n...)
	}
}

func lintDoc(file string, u unstructured.Unstructured, ex exceptions) (findings []lintFinding, skipped []string) {
	{
		if u.GetKind() == "Composition" && strings.HasPrefix(u.GetAPIVersion(), "apiextensions.crossplane.io/") {
			return lintComposition(file, u, ex)
		}
		// A rendered managed resource, e.g. from `crossplane render`.
		name := u.GetAnnotations()["crossplane.io/composition-resource-name"]
		if name == "" {
			name = u.GetName()
		}
		ann, has := u.GetAnnotations()["crossplane.io/external-name"]
		pin := []string(nil)
		if has && ann != "" {
			pin = []string{ann}
		}
		if p := checkPinDetail(u.GetAPIVersion(), u.GetKind(), pin, ex); p != nil {
			findings = append(findings, lintFinding{File: file, Where: name, Kind: u.GetKind(), Msg: p.Text, Res: name, Prob: p})
		}
	}
	return findings, nil
}

func lintComposition(file string, comp unstructured.Unstructured, ex exceptions) (findings []lintFinding, skipped []string) {
	check := func(where, stepName string, input map[string]interface{}) {
		resources, _, _ := unstructured.NestedSlice(input, "resources")
		sets, _, _ := unstructured.NestedSlice(input, "patchSets")
		for _, r := range resources {
			res, ok := r.(map[string]interface{})
			if !ok {
				continue
			}
			base, _, _ := unstructured.NestedMap(res, "base")
			b := unstructured.Unstructured{Object: base}
			name, _, _ := unstructured.NestedString(res, "name")
			if p := checkPinDetail(b.GetAPIVersion(), b.GetKind(), pins(res, sets), ex); p != nil {
				findings = append(findings, lintFinding{File: file, Where: fmt.Sprintf("%s resource %q", where, name), Kind: b.GetKind(), Msg: p.Text,
					Comp: comp.GetName(), Step: stepName, Res: name, Prob: p})
			}
		}
	}

	where := "Composition " + comp.GetName()
	// Legacy (Crossplane v1) Resources mode.
	if _, ok, _ := unstructured.NestedSlice(comp.Object, "spec", "resources"); ok {
		check(where, "", comp.Object["spec"].(map[string]interface{}))
	}
	steps, _, _ := unstructured.NestedSlice(comp.Object, "spec", "pipeline")
	for _, s := range steps {
		step, ok := s.(map[string]interface{})
		if !ok {
			continue
		}
		stepName, _, _ := unstructured.NestedString(step, "step")
		input, _, _ := unstructured.NestedMap(step, "input")
		if kind, _, _ := unstructured.NestedString(input, "kind"); kind != "Resources" {
			if len(input) > 0 { // steps without input (auto-ready) compose nothing
				fn, _, _ := unstructured.NestedString(step, "functionRef", "name")
				skipped = append(skipped, fn)
				if strings.Contains(fn, "go-templating") {
					findings = append(findings, templateMaybes(file, comp.GetName(), stepName, input)...)
				}
			}
			continue
		}
		check(fmt.Sprintf("%s step %q", where, stepName), stepName, input)
	}
	return findings, skipped
}

// pins returns the value or format string of every way the resource sets its
// external-name: a literal in base, or a patch (patch sets resolved). A raw
// field copy with no format yields "".
func pins(res map[string]interface{}, sets []interface{}) []string {
	var out []string
	if v, ok, _ := unstructured.NestedString(res, "base", "metadata", "annotations", "crossplane.io/external-name"); ok {
		out = append(out, v)
	}
	patches, _, _ := unstructured.NestedSlice(res, "patches")
	for i := 0; i < len(patches); i++ {
		p, ok := patches[i].(map[string]interface{})
		if !ok {
			continue
		}
		typ, _, _ := unstructured.NestedString(p, "type")
		if typ == "PatchSet" {
			set, _, _ := unstructured.NestedString(p, "patchSetName")
			for _, s := range sets {
				sm, _ := s.(map[string]interface{})
				if n, _, _ := unstructured.NestedString(sm, "name"); n == set {
					more, _, _ := unstructured.NestedSlice(sm, "patches")
					patches = append(patches, more...)
				}
			}
			continue
		}
		if strings.HasPrefix(typ, "To") { // ToCompositeFieldPath etc. write to the XR
			continue
		}
		to, _, _ := unstructured.NestedString(p, "toFieldPath")
		if strings.NewReplacer(`"`, "", "'", "").Replace(to) != extNamePath {
			continue
		}
		fmtStr, _, _ := unstructured.NestedString(p, "combine", "string", "fmt")
		transforms, _, _ := unstructured.NestedSlice(p, "transforms")
		for _, t := range transforms {
			tm, _ := t.(map[string]interface{})
			if f, ok, _ := unstructured.NestedString(tm, "string", "fmt"); ok {
				fmtStr = f
			}
		}
		out = append(out, fmtStr)
	}
	return out
}

// pinProblem is one finding, in the one-line form (Text, for CI logs and
// tests) and in parts for the human report.
type pinProblem struct{ Text, What, Why, Fix, Rule string }

const notPinnedWhy = "a create that is slow to report back can leave it empty; the next reconcile creates again and the resource wedges with external-create-failed"

func notPinnedProblem(text, field string) *pinProblem {
	fix := "Patch crossplane.io/external-name from the same field that sets the name."
	if field != "" {
		fix = "Patch crossplane.io/external-name from the same field that sets the name (external-name is " + field + ")."
	}
	return &pinProblem{Text: text, What: "external-name is not pinned", Why: notPinnedWhy, Fix: fix, Rule: "unpinned"}
}

func needsFullID(pin, prefix, why string) *pinProblem {
	return &pinProblem{
		Text: fmt.Sprintf("external-name is pinned to %s but this kind needs a full ID starting with %q (%s). Build the ID with CombineFromComposite, or drop the pin.", pinText(pin), prefix, why),
		What: fmt.Sprintf("external-name is pinned to %s, but this kind needs a full ID starting with %q", pinText(pin), prefix),
		Why:  why,
		Fix:  "Build the ID with CombineFromComposite, or drop the pin.",
		Rule: "id-format",
	}
}

// checkPin returns a problem description, or "" when the pins are fine.
func checkPin(apiVersion, kind string, pins []string, ex exceptions) string {
	if p := checkPinDetail(apiVersion, kind, pins, ex); p != nil {
		return p.Text
	}
	return ""
}

// checkPinDetail is checkPin with the finding in parts. The identity dataset
// is the source of truth; --exceptions entries override it for the kinds they list.
func checkPinDetail(apiVersion, kind string, pins []string, ex exceptions) *pinProblem {
	if _, ok := lookupRecord(apiVersion, kind); ok {
		linted++
	} else if in, _ := ex.lookup(apiVersion, kind); in {
		linted++
	}
	if inScope, idk := ex.lookup(apiVersion, kind); inScope {
		switch {
		case idk == nil:
			if len(pins) == 0 {
				return notPinnedProblem(notPinned, "")
			}
		case idk.IDPrefix != "":
			for _, p := range pins {
				if strings.HasPrefix(p, "%s") {
					continue // a format string starting with a placeholder cannot be resolved statically
				}
				if !strings.HasPrefix(p, idk.IDPrefix) {
					return needsFullID(p, idk.IDPrefix, idk.Why)
				}
			}
		}
		return nil
	}
	rec, ok := lookupRecord(apiVersion, kind)
	if !ok {
		return nil
	}
	if len(pins) == 0 {
		// Provider-generated kinds have nothing to pin.
		if rec.Identity != "provider-generated" && rec.Pinnable {
			return notPinnedProblem(notPinned+fmt.Sprintf(" (external-name is %s)", rec.ExternalNameIs), rec.ExternalNameIs)
		}
		return nil
	}
	switch rec.Identity {
	case "provider-generated":
		if rec.Provider == "provider-upjet-azure" {
			// Azure builds the ID from the subscription; a pin without it is wrong.
			for _, p := range pins {
				if strings.HasPrefix(p, "%s") {
					continue // a format string starting with a placeholder cannot be resolved statically
				}
				if !strings.HasPrefix(p, "/subscriptions/") {
					return needsFullID(p, "/subscriptions/", rec.WedgeReason)
				}
			}
			return nil
		}
		return &pinProblem{
			Text: fmt.Sprintf("external-name of %s is assigned by the cloud (%s); a pinned value is never the real ID. Remove the pin.", kind, rec.UpstreamFunc),
			What: fmt.Sprintf("external-name of %s is assigned by the cloud (%s)", kind, rec.UpstreamFunc),
			Why:  "a pinned value is never the real ID",
			Fix:  "Remove the pin.",
			Rule: "pinned-cloud-id",
		}
	case "name", "parameter", "templated":
		if !rec.Pinnable {
			return nil
		}
		for _, p := range pins {
			if strings.HasPrefix(p, "/subscriptions/") || strings.HasPrefix(p, "arn:") || strings.HasPrefix(p, "projects/") {
				return &pinProblem{
					Text: fmt.Sprintf("this kind takes the bare %s as external-name; the provider builds the full ID from template %s. Pin the bare value.", rec.ExternalNameIs, rec.IDTemplate),
					What: fmt.Sprintf("this kind takes the bare %s as external-name, but it is pinned to a full ID", rec.ExternalNameIs),
					Why:  fmt.Sprintf("the provider builds the full ID from template %s", rec.IDTemplate),
					Fix:  "Pin the bare value.",
					Rule: "id-format",
				}
			}
		}
	}
	return nil
}

// pinText renders a pin for an error message; "" means a plain field copy.
func pinText(p string) string {
	if p == "" {
		return "a plain field copy"
	}
	return strconv.Quote(p)
}

// lintCluster checks the Compositions installed in the cluster.
func lintCluster(kctx string, ex exceptions) (findings []lintFinding, skipped []string, err error) {
	dc, cluster, err := kube(kctx)
	if err != nil {
		return nil, nil, err
	}
	fmt.Fprintf(os.Stderr, "checking the Compositions installed on %s\n", cluster)
	list, err := dc.Resource(schema.GroupVersionResource{Group: "apiextensions.crossplane.io", Version: "v1", Resource: "compositions"}).
		List(context.Background(), metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, fmt.Errorf("no Compositions API on %s; is Crossplane installed on this cluster?", cluster)
		}
		return nil, nil, clusterErr(err, cluster)
	}
	for _, comp := range list.Items {
		f, n := lintComposition("Composition/"+comp.GetName(), comp, ex)
		findings, skipped = append(findings, f...), append(skipped, n...)
	}
	if len(list.Items) == 0 {
		fmt.Fprintln(os.Stderr, "note: no Compositions are installed on this cluster")
	}
	return findings, skipped, nil
}
