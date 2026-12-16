package main

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestCamel(t *testing.T) {
	if got := camel("fargate_profile_name"); got != "fargateProfileName" {
		t.Errorf("got %q", got)
	}
	if got := camel("name"); got != "name" {
		t.Errorf("got %q", got)
	}
}

func mkMR(apiVersion, kind, name string, forProvider map[string]interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]interface{}{"name": name},
		"spec":     map[string]interface{}{"forProvider": forProvider},
	}}
}

// The external-name must come from the field the kind's rule names, not
// always forProvider.name or metadata.name.
func TestExternalNameUsesDatasetField(t *testing.T) {
	u := mkMR("eks.aws.upbound.io/v1beta1", "FargateProfile", "fp1", map[string]interface{}{"fargateProfileName": "my-fp"})
	rec, ok := lookupRecord(u.GetAPIVersion(), u.GetKind())
	if !ok {
		t.Skip("FargateProfile not in dataset")
	}
	if got := externalName(u, "", rec); got != "my-fp" {
		t.Errorf("got %q, want my-fp", got)
	}
	if got := externalName(u, "override", rec); got != "override" {
		t.Errorf("override ignored: %q", got)
	}
	acc := mkMR("storage.azure.upbound.io/v1beta1", "Account", "acc1", map[string]interface{}{"name": "stacc1"})
	rec, _ = lookupRecord(acc.GetAPIVersion(), acc.GetKind())
	if got := externalName(acc, "", rec); got != "stacc1" {
		t.Errorf("got %q, want stacc1", got)
	}
	sub := mkMR("ec2.aws.upbound.io/v1beta1", "Subnet", "my-subnet", nil)
	rec, _ = lookupRecord(sub.GetAPIVersion(), sub.GetKind())
	if got := externalName(sub, "", rec); got != "" {
		t.Errorf("provider-generated kind must not be guessed, got %q", got)
	}
}

func TestClusterErr(t *testing.T) {
	gr := schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"}
	if msg := clusterErr(apierrors.NewForbidden(gr, "", errors.New("no")), clusterInfo{Context: "x"}).Error(); !strings.Contains(msg, "not allowed") {
		t.Errorf("forbidden: %s", msg)
	}
	if msg := clusterErr(errors.New("dial tcp: no such host"), clusterInfo{Context: "x", Host: "https://h"}).Error(); !strings.Contains(msg, "cannot reach the cluster (context x, https://h)") || !strings.Contains(msg, "--context") {
		t.Errorf("unreachable: %s", msg)
	}
}

func TestLintSkipsUnparsableFilesInDirectory(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "helm.yaml"), []byte("not: [valid"), 0o644)
	os.WriteFile(filepath.Join(dir, "cm.yaml"), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: x}\n"), 0o644)
	_, skipped, err := lintPath(dir, exceptions{})
	if err != nil {
		t.Fatalf("directory walk aborted: %v", err)
	}
	if len(skipped) != 1 || !strings.HasPrefix(skipped[0], fileSkip) {
		t.Errorf("skipped = %v", skipped)
	}
	// An explicitly named file that cannot be parsed is still an error.
	if _, _, err := lintPath(filepath.Join(dir, "helm.yaml"), exceptions{}); err == nil {
		t.Error("explicit bad file should error")
	}
}

func TestHashidRequiresAllFlags(t *testing.T) {
	r, w, _ := os.Pipe()
	old := os.Stderr
	os.Stderr = w
	code := cmdHashid([]string{"nacl-rule", "--nacl", "acl-1", "--egress=false", "--protocol", "tcp"})
	w.Close()
	os.Stderr = old
	b := make([]byte, 2048)
	n, _ := r.Read(b)
	if code != 2 || !strings.Contains(string(b[:n]), "--rule is required") {
		t.Errorf("code %d: %s", code, b[:n])
	}
}

func TestPlanRoundTripAndFilter(t *testing.T) {
	file := filepath.Join(t.TempDir(), "plan.yaml")
	entries := []planEntry{
		{Resource: "accounts.storage.azure.upbound.io/acc1", Problems: []string{"create-failed"}, ExternalName: "stacc1"},
		{Resource: "fargateprofiles.eks.aws.m.upbound.io/fp1", Namespace: "demo", ExternalName: ""},
	}
	if err := writePlan(file, clusterInfo{Context: "c", Host: "https://h"}, entries, map[int]string{1: "aws eks describe-fargate-profile"}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(file)
	if !strings.Contains(string(raw), "# TODO: fill in externalName. Look it up: aws eks") {
		t.Errorf("no TODO hint:\n%s", raw)
	}
	p, err := readPlan(file)
	if err != nil {
		t.Fatal(err)
	}
	if p.Cluster.Server != "https://h" || len(p.Resources) != 2 || p.Resources[1].Namespace != "demo" || p.Resources[0].ExternalName != "stacc1" {
		t.Errorf("round trip lost data: %+v", p)
	}

	tt := mrType{kind: "Account", singular: "account"}
	tt.gvr.Resource, tt.gvr.Group = "accounts", "storage.azure.upbound.io"
	f := filter{kind: "accounts", glob: "acc*", problems: []string{"create-failed"}}
	if !f.typeMatches(tt) || !f.resourceMatches(tt, "acc1", "", []string{"create-failed", "not-ready"}) {
		t.Error("filter should match")
	}
	if f.resourceMatches(tt, "other", "", []string{"create-failed"}) || f.resourceMatches(tt, "acc1", "", []string{"deleting"}) {
		t.Error("filter should reject")
	}
	if (filter{ns: "demo"}).resourceMatches(tt, "acc1", "", nil) {
		t.Error("namespace filter must exclude cluster-scoped kinds")
	}
}

func TestClusterErrUnauthorizedIsNotForbidden(t *testing.T) {
	msg := clusterErr(apierrors.NewUnauthorized("token expired"), clusterInfo{Context: "x", Host: "https://h"}).Error()
	if !strings.Contains(msg, "not logged in") || strings.Contains(msg, "platform-admin") {
		t.Errorf("unauthorized: %s", msg)
	}
	gr := schema.GroupResource{Resource: "subnets"}
	if msg := clusterErr(apierrors.NewForbidden(gr, "", errors.New("no")), clusterInfo{Context: "x"}).Error(); !strings.Contains(msg, "platform-admin") {
		t.Errorf("forbidden should mention platform-admin rights: %s", msg)
	}
}

func TestMatchExclude(t *testing.T) {
	cases := []struct {
		globs []string
		rel   string
		want  bool
	}{
		{[]string{"archive"}, "archive/a.yaml", true},
		{[]string{"archive"}, "base/archive/a.yaml", true},
		{[]string{"archive/"}, "archive/sub/a.yaml", true},
		{[]string{"*-old.yaml"}, "base/x-old.yaml", true},
		{[]string{"archive"}, "base/a.yaml", false},
		{nil, "a.yaml", false},
	}
	for _, c := range cases {
		if got := matchExclude(c.globs, c.rel); got != c.want {
			t.Errorf("matchExclude(%v, %q) = %v, want %v", c.globs, c.rel, got, c.want)
		}
	}
}

func TestTemplateMaybes(t *testing.T) {
	input := map[string]interface{}{"inline": map[string]interface{}{"template": `
---
apiVersion: storage.azure.upbound.io/v1beta1
kind: Account
metadata:
  name: a
---
apiVersion: network.azure.upbound.io/v1beta1
kind: VirtualNetwork
metadata:
  name: b
  annotations:
    crossplane.io/external-name: b
`}}
	got := templateMaybes("f.yaml", "comp", "step", input)
	if len(got) != 1 || got[0].Kind != "Account" || !got[0].Maybe {
		t.Errorf("want one maybe for Account, got %+v", got)
	}
}

func TestWrapAndReport(t *testing.T) {
	out := wrap("one two three four five six", "> ", "  ", 14)
	if out != "> one two\n  three four\n  five six" {
		t.Errorf("wrap = %q", out)
	}
	var b strings.Builder
	n := printLintReport(&b, style{}, []lintFinding{
		{File: "a.yaml", Line: 12, Comp: "c", Step: "s", Res: "r", Kind: "Subnet", Prob: &pinProblem{What: "bad", Why: "because", Fix: "do this", Rule: "bad"}},
		{File: "a.yaml", Comp: "c", Step: "t", Kind: "Account", Maybe: true, Msg: "Account in a template"},
	}, []string{"function-go-templating", "function-environment-configs"}, 5, false)
	s := b.String()
	if n != 1 || !strings.Contains(s, "✗ bad  c › s › r (Subnet)") || !strings.Contains(s, "Possible problems") ||
		!strings.Contains(s, "1 function-go-templating step(s)") || strings.Contains(s, "environment-configs") {
		t.Errorf("n=%d report:\n%s", n, s)
	}
}

// A fake crossplane CLI that prints a rendered, unpinned LinuxWebApp.
func fakeCrossplane(t *testing.T, fail bool) {
	t.Helper()
	bin := t.TempDir()
	body := "#!/bin/sh\ncat <<'YAML'\napiVersion: web.azure.upbound.io/v1beta1\nkind: LinuxWebApp\nmetadata:\n  name: rendered-app\n  annotations:\n    crossplane.io/composition-resource-name: app\nYAML\n"
	if fail {
		body = "#!/bin/sh\necho 'crossplane: error: boom' >&2\nexit 1\n"
	}
	if err := os.WriteFile(filepath.Join(bin, "crossplane"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DOCKER_HOST", "unix:///nonexistent")
	old := dockerCheck
	dockerCheck = func(string) error { return nil }
	t.Cleanup(func() { dockerCheck = old })
}

func renderFixture(t *testing.T) string {
	dir := t.TempDir()
	files := map[string]string{
		"xrd.yaml":   "apiVersion: apiextensions.crossplane.io/v1\nkind: CompositeResourceDefinition\nmetadata: {name: xapps.platform.example.org}\nspec:\n  group: platform.example.org\n  names: {kind: XApp}\n  claimNames: {kind: App}\n",
		"comp.yaml":  "apiVersion: apiextensions.crossplane.io/v1\nkind: Composition\nmetadata: {name: apps}\nspec:\n  compositeTypeRef: {apiVersion: platform.example.org/v1alpha1, kind: XApp}\n  pipeline:\n    - step: render\n      functionRef: {name: function-go-templating}\n      input: {apiVersion: gotemplating.fn.crossplane.io/v1beta1, kind: GoTemplate, source: Inline, inline: {template: \"x\"}}\n",
		"fn.yaml":    "apiVersion: pkg.crossplane.io/v1\nkind: Function\nmetadata: {name: function-go-templating}\nspec: {package: example.org/fn:v1}\n",
		"env.yaml":   "apiVersion: apiextensions.crossplane.io/v1beta1\nkind: EnvironmentConfig\nmetadata: {name: env}\n",
		"claim.yaml": "apiVersion: platform.example.org/v1alpha1\nkind: App\nmetadata: {name: demo, namespace: default}\nspec: {}\n",
	}
	for n, c := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestPlanRendersFindsEverything(t *testing.T) {
	dir := renderFixture(t)
	plan := planRenders(dir, lintOptions{NoGitignore: true}, exceptions{}, "")
	if len(plan.Jobs) != 1 || plan.Jobs[0].Name != "apps" || plan.Jobs[0].Example == nil || filepath.Base(plan.Jobs[0].Example.File) != "claim.yaml" {
		t.Fatalf("plan = %+v", plan.Jobs)
	}
	if len(plan.Jobs[0].Functions) != 1 || len(plan.Jobs[0].Missing) != 0 || len(plan.Required) < 1 {
		t.Errorf("functions/env not found: %+v required=%d", plan.Jobs[0], len(plan.Required))
	}
}

func TestLintRenderEndToEnd(t *testing.T) {
	fakeCrossplane(t, false)
	dir := renderFixture(t)
	opts := lintOptions{NoGitignore: true}
	static, skipped, err := lintPathOpts(dir, exceptions{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	outcomes, _, err := lintRender(dir, opts, exceptions{}, "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	findings, left := mergeRender(static, skipped, outcomes, exceptions{})
	if len(findings) != 1 || findings[0].Comp != "apps" || findings[0].Kind != "LinuxWebApp" || filepath.Base(findings[0].File) != "comp.yaml" {
		t.Errorf("findings = %+v", findings)
	}
	for _, s := range left {
		if composes(s) {
			t.Errorf("rendered Composition should not leave skipped steps: %v", left)
		}
	}
}

func TestLintRenderFailureKeepsSkippedSteps(t *testing.T) {
	fakeCrossplane(t, true)
	dir := renderFixture(t)
	opts := lintOptions{NoGitignore: true}
	static, skipped, _ := lintPathOpts(dir, exceptions{}, opts)
	outcomes, _, err := lintRender(dir, opts, exceptions{}, "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(outcomes) != 1 || outcomes[0].Err == nil || !strings.Contains(outcomes[0].Err.Error(), "boom") {
		t.Fatalf("outcomes = %+v", outcomes)
	}
	_, left := mergeRender(static, skipped, outcomes, exceptions{})
	if len(left) == 0 {
		t.Error("a Composition that could not be rendered must stay in the not-checked list")
	}
}

func TestRenderNeedsDocker(t *testing.T) {
	fakeCrossplane(t, false)
	dockerCheck = func(string) error { return errors.New("--render needs Docker") }
	defer func() { dockerCheck = checkDocker }()
	dir := renderFixture(t)
	if _, _, err := lintRender(dir, lintOptions{NoGitignore: true}, exceptions{}, "", io.Discard); err == nil || !strings.Contains(err.Error(), "Docker") {
		t.Errorf("want a Docker error, got %v", err)
	}
}

func TestGitopsTool(t *testing.T) {
	verbose = true
	defer func() { verbose = false }()
	u := &unstructured.Unstructured{Object: map[string]interface{}{"metadata": map[string]interface{}{
		"name": "x", "annotations": map[string]interface{}{"argocd.argoproj.io/tracking-id": "platform-base:ec2.aws.upbound.io/Subnet:default/x"},
	}}}
	if tool, app := gitopsTool(u); tool != "ArgoCD" || app != "platform-base" {
		t.Errorf("argocd: %s %s", tool, app)
	}
	u = &unstructured.Unstructured{Object: map[string]interface{}{"metadata": map[string]interface{}{
		"name": "x", "labels": map[string]interface{}{"kustomize.toolkit.fluxcd.io/name": "apps", "kustomize.toolkit.fluxcd.io/namespace": "flux-system"},
	}}}
	if tool, app := gitopsTool(u); tool != "Flux" || app != "flux-system/apps" {
		t.Errorf("flux: %s %s", tool, app)
	}
	if tool, _ := gitopsTool(&unstructured.Unstructured{Object: map[string]interface{}{"metadata": map[string]interface{}{"name": "x"}}}); tool != "" {
		t.Errorf("plain object must not look GitOps-managed")
	}
	if argoApp(&unstructured.Unstructured{Object: map[string]interface{}{"metadata": map[string]interface{}{"name": "x", "annotations": map[string]interface{}{"argocd.argoproj.io/tracking-id": "platform-base:g/K:ns/x"}}}}) != "platform-base" || argoApp(u) != "" || argoApp(&unstructured.Unstructured{Object: map[string]interface{}{"metadata": map[string]interface{}{"name": "x", "labels": map[string]interface{}{"kustomize.toolkit.fluxcd.io/name": "apps"}}}}) != "" {
		t.Errorf("argoApp must name ArgoCD apps only")
	}
	var b strings.Builder
	printOrigin(&b, style{}, origin{Tool: "ArgoCD", App: "a", Composition: "webapp", CompRes: "web-app", XR: "XWebApp/demo"}, nil)
	var b2 strings.Builder
	printOrigin(&b2, style{}, origin{Composition: "webapp", XR: "XWebApp/demo"}, &record{Pinnable: false})
	if !strings.Contains(b2.String(), "cannot be pinned in Git") || strings.Contains(b2.String(), "lint --fix") {
		t.Errorf("cloud-assigned kind advice:\n%s", b2.String())
	}
	s := b.String()
	if !strings.Contains(s, "ArgoCD manages this object (a)") || !strings.Contains(s, "Composition webapp, resource web-app") || !strings.Contains(s, "lint --fix") {
		t.Errorf("origin output:\n%s", s)
	}
}

func ciFinding() lintFinding {
	return lintFinding{File: "base/a.yaml", Line: 12, Comp: "webapp", Step: "s", Res: "web-app", Kind: "LinuxWebApp",
		Prob: &pinProblem{What: "external-name is not pinned", Why: "because, really", Fix: "pin it", Rule: "unpinned"}}
}

func TestBaseline(t *testing.T) {
	file := filepath.Join(t.TempDir(), "baseline.json")
	old := ciFinding()
	if n, err := writeBaseline(file, []lintFinding{old}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	// Same finding on another line is still known; a new resource is not.
	moved := old
	moved.Line = 99
	other := old
	other.Res = "other-app"
	kept, known, err := applyBaseline(file, []lintFinding{moved, other})
	if err != nil || known != 1 || len(kept) != 1 || kept[0].Res != "other-app" {
		t.Errorf("kept=%v known=%d err=%v", kept, known, err)
	}
}

func TestGitHubAndSARIF(t *testing.T) {
	var b strings.Builder
	printGitHub(&b, []lintFinding{ciFinding(), {File: "t.yaml", Maybe: true, Kind: "Account", Msg: "in a template", Comp: "c", Step: "s"}})
	out := b.String()
	if !strings.HasPrefix(out, "::error file=base/a.yaml,line=12,title=xdoc unpinned::") || !strings.Contains(out, "::warning file=t.yaml,title=xdoc template-maybe::") || strings.Count(out, "\n") != 2 {
		t.Errorf("github:\n%s", out)
	}
	b.Reset()
	if err := printSARIF(&b, []lintFinding{ciFinding()}); err != nil {
		t.Fatal(err)
	}
	var doc map[string]interface{}
	if err := json.Unmarshal([]byte(b.String()), &doc); err != nil {
		t.Fatalf("sarif is not JSON: %v", err)
	}
	if doc["version"] != "2.1.0" || !strings.Contains(b.String(), `"startLine": 12`) || !strings.Contains(b.String(), `"ruleId": "unpinned"`) || !strings.Contains(b.String(), "partialFingerprints") {
		t.Errorf("sarif:\n%s", b.String())
	}
}

func TestHintFlag(t *testing.T) {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	_, err := parse(fs, []string{"--cluster", "x"})
	if err == nil || !strings.Contains(err.Error(), "did you mean --context?") {
		t.Errorf("cluster hint: %v", err)
	}
	fs = flag.NewFlagSet("fix", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	_, err = parse(fs, []string{"--older-than=1h"})
	if err == nil || !strings.Contains(err.Error(), "scan has --older-than") {
		t.Errorf("older-than hint: %v", err)
	}
}
