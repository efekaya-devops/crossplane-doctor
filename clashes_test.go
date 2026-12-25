package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setOf(t *testing.T, comp, composite, docs string) clashSet {
	t.Helper()
	l, err := parseLife([]byte(xrDoc + docs))
	if err != nil {
		t.Fatal(err)
	}
	return clashSet{Comp: comp, File: comp + ".yaml", Composite: composite, Res: l.res}
}

func clashOf(name, ext string) string {
	return composedYAML("r", netAPI, "Subnet", name, ext, "spec: {forProvider: {}}")
}

func inNamespace(s clashSet, ns string) clashSet {
	for _, u := range s.Res {
		u.SetNamespace(ns)
	}
	return s
}

func TestFindClashes(t *testing.T) {
	for _, c := range []struct {
		name         string
		a, b         clashSet
		want         int    // findings in total
		contains     string // in the first finding
		notContained string
	}{
		{"same object name", setOf(t, "a", "g/XA", clashOf("snet-xdocclash", "")), setOf(t, "b", "g/XB", clashOf("snet-xdocclash", "")), 2, "refuses the second claim", "deleting one claim"},
		{"same composite kind cannot clash", setOf(t, "a", "g/XA", clashOf("snet", "")), setOf(t, "b", "g/XA", clashOf("snet", "")), 0, "", ""},
		{"same external-name, other object name", setOf(t, "a", "g/XA", clashOf("one", "snet")), setOf(t, "b", "g/XB", clashOf("two", "snet")), 2, "deleting one claim deletes it for both", "refuses"},
		{"nothing in common", setOf(t, "a", "g/XA", clashOf("one", "x")), setOf(t, "b", "g/XB", clashOf("two", "y")), 0, "", ""},
		{"generated name is skipped", setOf(t, "a", "g/XA", clashOf("", "")), setOf(t, "b", "g/XB", clashOf("", "")), 0, "", ""},
		{"same name and external-name is one clash", setOf(t, "a", "g/XA", clashOf("same", "snet")), setOf(t, "b", "g/XB", clashOf("same", "snet")), 2, "refuses the second claim", "deleting one claim"},
		{"same name in another namespace", setOf(t, "a", "g/XA", clashOf("same", "")), inNamespace(setOf(t, "b", "g/XB", clashOf("same", "")), "other"), 0, "", ""},
		{"other kind, same name", setOf(t, "a", "g/XA", clashOf("same", "")), setOf(t, "b", "g/XB", composedYAML("r", netAPI, "VirtualNetwork", "same", "", "spec: {forProvider: {}}")), 0, "", ""},
		{"external-name of a plain object does not count", setOf(t, "a", "g/XA", composedYAML("r", "v1", "ConfigMap", "one", "same", "data: {}")), setOf(t, "b", "g/XB", composedYAML("r", "v1", "ConfigMap", "two", "same", "data: {}")), 0, "", ""},
	} {
		got := findClashes([]clashSet{c.a, c.b})
		if len(got) != c.want {
			t.Errorf("%s: got %d findings, want %d: %+v", c.name, len(got), c.want, got)
			continue
		}
		if c.want > 0 && (got[0].Prob.Rule != "name-clash" || !strings.Contains(got[0].Msg, c.contains) || (c.notContained != "" && strings.Contains(got[0].Msg, c.notContained))) {
			t.Errorf("%s: message %q", c.name, got[0].Msg)
		}
	}
}

func TestFindClashesOneFindingPerCompositionAndResource(t *testing.T) {
	two := clashOf("nn", "") + composedYAML("r2", netAPI, "VirtualNetwork", "v", "", "spec: {forProvider: {}}")
	got := findClashes([]clashSet{
		setOf(t, "a", "g/XA", two),
		setOf(t, "b", "g/XB", clashOf("nn", "")),
		setOf(t, "c", "g/XC", clashOf("nn", "")),
	})
	if len(got) != 3 || got[0].Comp != "a" || !strings.Contains(got[0].Msg, "b/r, c/r") {
		t.Errorf("want one finding per Composition naming both others: %+v", got)
	}
}

func TestNameClashIsNotIgnorableByComment(t *testing.T) {
	f := lintFinding{File: "none.yaml", Comp: "a", Res: "r", Via: "ex.yaml", Prob: &pinProblem{Rule: "name-clash"}}
	if kept, n, _ := applyIgnores([]lintFinding{f}); len(kept) != 1 || n != 0 {
		t.Error("rendered findings are not reached by xdoc:ignore; the docs say baseline only")
	}
}

func TestNameClashBaseline(t *testing.T) {
	f := findClashes([]clashSet{setOf(t, "a", "g/XA", clashOf("nn", "")), setOf(t, "b", "g/XB", clashOf("nn", ""))})
	file := filepath.Join(t.TempDir(), "base.json")
	if n, err := writeBaseline(file, f); err != nil || n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if kept, known, _ := applyBaseline(file, f); len(kept) != 0 || known != 2 {
		t.Errorf("recorded clashes must be known: kept=%d known=%d", len(kept), known)
	}
}

// A fake crossplane CLI: every Composition composes a Subnet, named after the
// composite unless the Composition file says "fails".
func fakeClashCrossplane(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	body := `#!/bin/sh
if grep -q 'name: fails' "$3"; then echo 'crossplane: error: boom' >&2; exit 1; fi
name=$(grep -m1 '  name:' "$2" | sed 's/.*name: //')
res=snet; if grep -q 'second: true' "$2"; then res=snet2; name=other-$name; fi
cat <<YAML
apiVersion: network.azure.upbound.io/v1beta1
kind: Subnet
metadata:
  name: snet-$name
  annotations:
    crossplane.io/composition-resource-name: $res
spec: {forProvider: {}}
YAML
`
	if err := os.WriteFile(filepath.Join(bin, "crossplane"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DOCKER_HOST", "unix:///nonexistent")
	old := dockerCheck
	dockerCheck = func(string) error { return nil }
	t.Cleanup(func() { dockerCheck = old })
}

func TestLintClashesEndToEnd(t *testing.T) {
	fakeClashCrossplane(t)
	dir := t.TempDir()
	comp := func(name, kind string) string {
		return "apiVersion: apiextensions.crossplane.io/v1\nkind: Composition\nmetadata: {name: " + name + "}\nspec: {compositeTypeRef: {apiVersion: ex.org/v1, kind: " + kind + "}, pipeline: []}\n---\n" +
			"apiVersion: ex.org/v1\nkind: " + kind + "\nmetadata: {name: ex-" + name + ", namespace: ns}\n---\n"
	}
	// The fake names the Subnet after the example, so the shared name makes them equal.
	if err := os.WriteFile(filepath.Join(dir, "all.yaml"), []byte(comp("a", "XA")+comp("b", "XB")+comp("fails", "XC")), 0o644); err != nil {
		t.Fatal(err)
	}
	// A second example of Composition a composes another resource: both count.
	if err := os.WriteFile(filepath.Join(dir, "z.yaml"), []byte("apiVersion: ex.org/v1\nkind: XA\nmetadata: {name: ex-a2}\nspec: {second: true}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, notes, err := lintClashes(dir, lintOptions{NoGitignore: true}, exceptions{}, "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(f) != 2 || f[0].Comp != "a" || f[1].Comp != "b" || f[0].Prob.Rule != "name-clash" {
		t.Errorf("findings = %+v", f)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "fails not checked") {
		t.Errorf("a failed render is only a note: %v", notes)
	}
}
