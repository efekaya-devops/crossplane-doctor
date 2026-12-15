package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const compHead = `apiVersion: apiextensions.crossplane.io/v1
kind: Composition
metadata:
  name: webapp
spec:
  compositeTypeRef: {apiVersion: platform.example.org/v1alpha1, kind: XWebApp}
  mode: Pipeline
  pipeline:
    - step: create-resources
      functionRef: {name: function-patch-and-transform}
      input:
        apiVersion: pt.fn.crossplane.io/v1beta1
        kind: Resources
        resources:
`

func writeComp(t *testing.T, content string) (string, []byte) {
	t.Helper()
	f := filepath.Join(t.TempDir(), "comp.yaml")
	if err := os.WriteFile(f, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return f, []byte(content)
}

func fixOnce(t *testing.T, content string) (fileFix, []lintFinding) {
	t.Helper()
	file, data := writeComp(t, content)
	findings, _, err := lintStream(file, bytes.NewReader(data), exceptions{})
	if err != nil {
		t.Fatal(err)
	}
	addLines(findings)
	return planFileFix(file, data, findings), findings
}

// onlyInsertions checks that every old line is still there, in order, so the
// edit added lines and changed nothing else.
func onlyInsertions(old, new string) bool {
	ol, nl := strings.Split(old, "\n"), strings.Split(new, "\n")
	i := 0
	for _, l := range nl {
		if i < len(ol) && l == ol[i] {
			i++
		}
	}
	return i == len(ol)
}

func webApp(patches string) string {
	return compHead + `          - name: web-app
            base:
              apiVersion: web.azure.upbound.io/v1beta1
              kind: LinuxWebApp
              spec:
                forProvider: {}
` + patches
}

func TestFixSpecExample(t *testing.T) {
	in := webApp(`            patches:
              - fromFieldPath: metadata.name
                toFieldPath: metadata.name
                transforms: [{ type: string, string: { type: Format, fmt: "app-%s" } }]
`)
	r, _ := fixOnce(t, in)
	want := `              - fromFieldPath: metadata.name
                toFieldPath: metadata.name
                transforms: [{ type: string, string: { type: Format, fmt: "app-%s" } }]
              - fromFieldPath: metadata.name
                toFieldPath: metadata.annotations[crossplane.io/external-name]
                transforms: [{ type: string, string: { type: Format, fmt: "app-%s" } }]
`
	if !strings.HasSuffix(string(r.New), want) || len(r.Items) != 1 || !r.Items[0].fixable() {
		t.Fatalf("items %+v\n%s", r.Items, r.New)
	}
	if err := verifyFix(r); err != nil {
		t.Error(err)
	}
	var b strings.Builder
	lines, _, _ := splitLines(r.Old)
	unifiedDiff(&b, style{}, "comp.yaml", lines, r.Edits)
	d := b.String()
	if !strings.Contains(d, "+              - fromFieldPath: metadata.name\n+                toFieldPath: metadata.annotations[crossplane.io/external-name]\n+                transforms:") ||
		!strings.Contains(d, "@@ -") {
		t.Errorf("diff:\n%s", d)
	}
	// Idempotent: nothing more to do on the result.
	again, _ := fixOnce(t, string(r.New))
	if len(again.Edits) != 0 || len(again.Items) != 0 {
		t.Errorf("second run changed something: %+v", again.Items)
	}
}

func TestFixPatchKinds(t *testing.T) {
	cases := map[string]string{
		"implicit FromCompositeFieldPath": `            patches:
              - fromFieldPath: spec.name
                toFieldPath: metadata.name
`,
		"FromEnvironmentFieldPath": `            patches:
              - type: FromEnvironmentFieldPath
                fromFieldPath: name
                toFieldPath: metadata.name
`,
		"CombineFromComposite": `            patches:
              - type: CombineFromComposite
                combine:
                  variables:
                    - fromFieldPath: spec.a
                    - fromFieldPath: spec.b
                  strategy: string
                  string: { fmt: "%s-%s" }
                toFieldPath: metadata.name
                policy:
                  fromFieldPath: Required
`,
		"comments and blank lines": `            patches:
              # the name
              - fromFieldPath: spec.name   # trailing comment
                toFieldPath: metadata.name

              # another patch, untouched
              - fromFieldPath: spec.location
                toFieldPath: spec.forProvider.location
`,
	}
	for name, patches := range cases {
		t.Run(name, func(t *testing.T) {
			in := webApp(patches)
			r, _ := fixOnce(t, in)
			if len(r.Items) != 1 || !r.Items[0].fixable() {
				t.Fatalf("items %+v", r.Items)
			}
			out := string(r.New)
			if !onlyInsertions(in, out) || strings.Count(out, "metadata.annotations[crossplane.io/external-name]") != 1 {
				t.Errorf("not an insertion only:\n%s", out)
			}
			if err := verifyFix(r); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestFixLiteralName(t *testing.T) {
	noAnn := compHead + `          - name: web-app
            base:
              apiVersion: web.azure.upbound.io/v1beta1
              kind: LinuxWebApp
              metadata:
                name: my-app
              spec:
                forProvider: {}
`
	r, _ := fixOnce(t, noAnn)
	if len(r.Items) != 1 || !r.Items[0].fixable() || !strings.Contains(string(r.New), "                annotations:\n                  crossplane.io/external-name: my-app\n") {
		t.Fatalf("no annotations: %+v\n%s", r.Items, r.New)
	}
	if err := verifyFix(r); err != nil {
		t.Error(err)
	}
	withAnn := strings.Replace(noAnn, "                name: my-app\n", "                name: my-app\n                annotations:\n                  other: x\n", 1)
	r, _ = fixOnce(t, withAnn)
	if !strings.Contains(string(r.New), "                  other: x\n                  crossplane.io/external-name: my-app\n") || !onlyInsertions(withAnn, string(r.New)) {
		t.Fatalf("with annotations:\n%s", r.New)
	}
	if err := verifyFix(r); err != nil {
		t.Error(err)
	}
}

func TestFixLeavesOtherCasesAlone(t *testing.T) {
	// A pinnable: no kind, an already pinned kind: no finding, no change.
	fn := compHead + `          - name: app
            base:
              apiVersion: web.azure.upbound.io/v1beta1
              kind: LinuxFunctionApp
            patches:
              - fromFieldPath: metadata.name
                toFieldPath: metadata.name
`
	if r, _ := fixOnce(t, fn); len(r.Items) != 0 || len(r.Edits) != 0 || string(r.New) != fn {
		t.Errorf("LinuxFunctionApp must stay untouched: %+v", r.Items)
	}
	pinned := webApp(`            patches:
              - fromFieldPath: metadata.name
                toFieldPath: metadata.name
              - fromFieldPath: metadata.name
                toFieldPath: metadata.annotations[crossplane.io/external-name]
`)
	if r, _ := fixOnce(t, pinned); len(r.Items) != 0 || string(r.New) != pinned {
		t.Errorf("already pinned must not change")
	}
	two := webApp(`            patches:
              - fromFieldPath: spec.a
                toFieldPath: metadata.name
              - fromFieldPath: spec.b
                toFieldPath: metadata.name
`)
	r, _ := fixOnce(t, two)
	if len(r.Items) != 1 || r.Items[0].fixable() || !strings.Contains(r.Items[0].Reason, "2 patches") || string(r.New) != two {
		t.Errorf("two name patches: %+v", r.Items)
	}
	none := webApp("")
	r, _ = fixOnce(t, none)
	if len(r.Items) != 1 || r.Items[0].fixable() || !strings.Contains(r.Items[0].Reason, "no deterministic name source") {
		t.Errorf("no name source: %+v", r.Items)
	}
}

func TestFixTemplateStepIsSuggestionOnly(t *testing.T) {
	in := `apiVersion: apiextensions.crossplane.io/v1
kind: Composition
metadata:
  name: tmpl
spec:
  compositeTypeRef: {apiVersion: platform.example.org/v1alpha1, kind: XT}
  pipeline:
    - step: render
      functionRef: {name: function-go-templating}
      input:
        apiVersion: gotemplating.fn.crossplane.io/v1beta1
        kind: GoTemplate
        source: Inline
        inline:
          template: |
            apiVersion: storage.azure.upbound.io/v1beta1
            kind: Account
            metadata:
              name: a
`
	file, data := writeComp(t, in)
	findings, _, _ := lintStream(file, bytes.NewReader(data), exceptions{})
	addLines(findings)
	r := planFileFix(file, data, findings)
	if len(r.Suggestions) != 1 || r.Suggestions[0].Kind != "Account" || len(r.Edits) != 0 || string(r.New) != in {
		t.Errorf("suggestions %+v", r.Suggestions)
	}
}

func TestFixMultiDocAndCRLF(t *testing.T) {
	in := "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: keep}\n---\n" + webApp(`            patches:
              - fromFieldPath: spec.name
                toFieldPath: metadata.name
`) + "---\n# trailing doc\nkind: Other\n"
	r, _ := fixOnce(t, in)
	if !onlyInsertions(in, string(r.New)) || !strings.HasPrefix(string(r.New), "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: keep}\n---\n") || !strings.HasSuffix(string(r.New), "---\n# trailing doc\nkind: Other\n") {
		t.Errorf("multi-doc changed more than the pin:\n%s", r.New)
	}
	if err := verifyFix(r); err != nil {
		t.Error(err)
	}
	crlf := strings.ReplaceAll(in, "\n", "\r\n")
	r, _ = fixOnce(t, crlf)
	if len(r.Items) != 1 || !r.Items[0].fixable() {
		t.Fatalf("crlf items %+v", r.Items)
	}
	if strings.Contains(strings.ReplaceAll(string(r.New), "\r\n", ""), "\n") {
		t.Errorf("CRLF file got bare line feeds")
	}
	if err := verifyFix(r); err != nil {
		t.Error(err)
	}
}

func TestFixRefusals(t *testing.T) {
	for _, args := range [][]string{{"-", "--fix", "--write"}, {"--fix", "--cluster"}, {"--write"}, {"--fix", "--render"}} {
		old := os.Stderr
		devnull, _ := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		os.Stderr = devnull
		code := cmdLint(args)
		os.Stderr = old
		devnull.Close()
		if code != 2 {
			t.Errorf("lint %v exit %d, want 2", args, code)
		}
	}
}

func TestIgnoreComment(t *testing.T) {
	with := func(comment string) string {
		return webApp("            patches:\n              - fromFieldPath: spec.name\n                toFieldPath: metadata.name\n") + comment
	}
	// Comment inside the resource, with a reason: finding accepted.
	in := compHead + `          - name: web-app
            # xdoc:ignore unpinned -- #344, the provider writes the full ID back
            base:
              apiVersion: web.azure.upbound.io/v1beta1
              kind: LinuxWebApp
`
	file, data := writeComp(t, in)
	findings, _, _ := lintStream(file, bytes.NewReader(data), exceptions{})
	addLines(findings)
	kept, suppressed, bad := applyIgnores(findings)
	if len(kept) != 0 || suppressed != 1 || len(bad) != 0 {
		t.Errorf("kept=%v suppressed=%d bad=%v", kept, suppressed, bad)
	}
	// Without a reason it does not count.
	noReason := strings.Replace(in, " -- #344, the provider writes the full ID back", "", 1)
	file, data = writeComp(t, noReason)
	findings, _, _ = lintStream(file, bytes.NewReader(data), exceptions{})
	addLines(findings)
	kept, suppressed, bad = applyIgnores(findings)
	if len(kept) != 1 || suppressed != 0 || len(bad) != 1 || !strings.Contains(bad[0], "needs a reason") {
		t.Errorf("no reason: kept=%v suppressed=%d bad=%v", kept, suppressed, bad)
	}
	// A different rule does not suppress.
	other := strings.Replace(in, "xdoc:ignore unpinned", "xdoc:ignore id-format", 1)
	file, data = writeComp(t, other)
	findings, _, _ = lintStream(file, bytes.NewReader(data), exceptions{})
	addLines(findings)
	if kept, _, _ = applyIgnores(findings); len(kept) != 1 {
		t.Errorf("another rule must not suppress")
	}
	_ = with
}
