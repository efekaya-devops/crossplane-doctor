package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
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
}

func (f lintFinding) String() string {
	return fmt.Sprintf("%s: %s (%s): %s", f.File, f.Where, f.Kind, f.Msg)
}

// fileSkip marks entries of lintPath's skipped list that are files that could
// not be parsed, not pipeline functions.
const fileSkip = "file: "

// linted counts the composed resources of known providers checked so far.
var linted int

// lintPath checks every YAML file under path ("-" reads stdin). skipped holds
// the function name of every pipeline step it could not check.
func lintPath(path string, ex exceptions) (findings []lintFinding, skipped []string, err error) {
	check := func(name string, r io.Reader) error {
		f, n, err := lintStream(name, r, ex)
		findings, skipped = append(findings, f...), append(skipped, n...)
		return err
	}
	if path == "-" {
		return findings, skipped, check("<stdin>", os.Stdin)
	}
	info, serr := os.Stat(path)
	if serr != nil {
		return nil, nil, serr
	}
	err = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if ext := filepath.Ext(p); ext != ".yaml" && ext != ".yml" {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		if err := check(p, f); err != nil {
			if !info.IsDir() {
				return err
			}
			// Helm templates and other non-YAML files live next to
			// compositions; report them but keep going.
			skipped = append(skipped, fileSkip+err.Error())
		}
		return nil
	})
	return findings, skipped, err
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
		u := unstructured.Unstructured{Object: doc}
		if u.GetKind() == "Composition" && strings.HasPrefix(u.GetAPIVersion(), "apiextensions.crossplane.io/") {
			f, n := lintComposition(file, u, ex)
			findings, skipped = append(findings, f...), append(skipped, n...)
			continue
		}
		// A rendered managed resource, e.g. from `crossplane render`.
		name := u.GetName()
		if name == "" {
			name = u.GetAnnotations()["crossplane.io/composition-resource-name"]
		}
		ann, has := u.GetAnnotations()["crossplane.io/external-name"]
		pin := []string(nil)
		if has && ann != "" {
			pin = []string{ann}
		}
		if f := checkPin(u.GetAPIVersion(), u.GetKind(), pin, ex); f != "" {
			findings = append(findings, lintFinding{file, name, u.GetKind(), f})
		}
	}
}

func lintComposition(file string, comp unstructured.Unstructured, ex exceptions) (findings []lintFinding, skipped []string) {
	check := func(where string, input map[string]interface{}) {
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
			if f := checkPin(b.GetAPIVersion(), b.GetKind(), pins(res, sets), ex); f != "" {
				findings = append(findings, lintFinding{file, fmt.Sprintf("%s resource %q", where, name), b.GetKind(), f})
			}
		}
	}

	where := "Composition " + comp.GetName()
	// Legacy (Crossplane v1) Resources mode.
	if _, ok, _ := unstructured.NestedSlice(comp.Object, "spec", "resources"); ok {
		check(where, comp.Object["spec"].(map[string]interface{}))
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
			}
			continue
		}
		check(fmt.Sprintf("%s step %q", where, stepName), input)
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

// checkPin returns a problem description, or "" when the pins are fine.
// The identity dataset is the source of truth; --exceptions entries override
// it for the kinds they list.
func checkPin(apiVersion, kind string, pins []string, ex exceptions) string {
	if _, ok := lookupRecord(apiVersion, kind); ok {
		linted++
	} else if in, _ := ex.lookup(apiVersion, kind); in {
		linted++
	}
	if inScope, idk := ex.lookup(apiVersion, kind); inScope {
		switch {
		case idk == nil:
			if len(pins) == 0 {
				return notPinned
			}
		case idk.IDPrefix != "":
			for _, p := range pins {
				if strings.HasPrefix(p, "%s") {
					continue // a format string starting with a placeholder cannot be resolved statically
				}
				if !strings.HasPrefix(p, idk.IDPrefix) {
					return fmt.Sprintf("external-name is pinned to %s but this kind needs a full ID starting with %q (%s). Build the ID with CombineFromComposite, or drop the pin.", pinText(p), idk.IDPrefix, idk.Why)
				}
			}
		}
		return ""
	}
	rec, ok := lookupRecord(apiVersion, kind)
	if !ok {
		return ""
	}
	if len(pins) == 0 {
		// Provider-generated kinds have nothing to pin.
		if rec.Identity != "provider-generated" && rec.Pinnable {
			return notPinned + fmt.Sprintf(" (external-name is %s)", rec.ExternalNameIs)
		}
		return ""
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
					return fmt.Sprintf("external-name is pinned to %s but this kind needs a full ID starting with %q (%s). Build the ID with CombineFromComposite, or drop the pin.", pinText(p), "/subscriptions/", rec.WedgeReason)
				}
			}
			return ""
		}
		return fmt.Sprintf("external-name of %s is assigned by the cloud (%s); a pinned value is never the real ID. Remove the pin.", kind, rec.UpstreamFunc)
	case "name", "parameter", "templated":
		if !rec.Pinnable {
			return ""
		}
		for _, p := range pins {
			if strings.HasPrefix(p, "/subscriptions/") || strings.HasPrefix(p, "arn:") || strings.HasPrefix(p, "projects/") {
				return fmt.Sprintf("this kind takes the bare %s as external-name; the provider builds the full ID from template %s. Pin the bare value.", rec.ExternalNameIs, rec.IDTemplate)
			}
		}
	}
	return ""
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
		f, n := lintComposition("cluster", comp, ex)
		findings, skipped = append(findings, f...), append(skipped, n...)
	}
	if len(list.Items) == 0 {
		fmt.Fprintln(os.Stderr, "note: no Compositions are installed on this cluster")
	}
	return findings, skipped, nil
}
