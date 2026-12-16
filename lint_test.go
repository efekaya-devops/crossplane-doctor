package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLint(t *testing.T) {
	ex, err := loadExceptions("")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		path  string
		want  []string // "<where> (<kind>)" fragments, in order
		notes int
	}{
		{"testdata/good", nil, 1},
		{"testdata/bad", []string{
			`resource "storage" (Account): crossplane.io/external-name is not pinned`,
			`resource "app" (LinuxFunctionApp): external-name is pinned to a plain field copy`,
			`resource "subnet" (Subnet): external-name of Subnet is assigned by the cloud (IdentifierFromProvider); a pinned value is never the real ID. Remove the pin.`,
			`resource "webapp" (LinuxWebApp): this kind takes the bare name as external-name`,
			`resource "vnet" (VirtualNetwork): crossplane.io/external-name is not pinned`,
			`resource "bucket" (Bucket): crossplane.io/external-name is not pinned`,
		}, 0},
		{"testdata/rendered.yaml", []string{`db (FlexibleServerDatabase): crossplane.io/external-name is not pinned`}, 0},
	}
	for _, c := range cases {
		findings, notes, err := lintPath(c.path, ex)
		if err != nil {
			t.Fatal(err)
		}
		if len(findings) != len(c.want) || len(notes) != c.notes {
			t.Fatalf("%s: got %d findings %v and %d notes, want %d and %d", c.path, len(findings), findings, len(notes), len(c.want), c.notes)
		}
		for i, w := range c.want {
			if !strings.Contains(findings[i].String(), w) {
				t.Errorf("%s: finding %d = %q, want it to contain %q", c.path, i, findings[i], w)
			}
		}
	}
}

func TestCheckPinDataset(t *testing.T) {
	ex := exceptions{} // no override file
	cases := []struct {
		apiVersion, kind string
		pins             []string
		want             string // "" means no finding
	}{
		// provider-generated, azure: only a full ID pin is fine
		{"web.azure.upbound.io/v1beta1", "LinuxFunctionApp", []string{""}, `external-name is pinned to a plain field copy`},
		{"web.azure.upbound.io/v1beta1", "LinuxFunctionApp", []string{"/subscriptions/a/b"}, ""},
		{"web.azure.upbound.io/v1beta1", "LinuxFunctionApp", nil, ""},
		// a placeholder-first format string cannot be resolved statically
		{"dbforpostgresql.azure.upbound.io/v1beta1", "FlexibleServerConfiguration", []string{"%s/configurations/max_connections"}, ""},
		{"dbforpostgresql.azure.upbound.io/v1beta1", "FlexibleServerConfiguration", []string{"bare-%s"}, `needs a full ID`},
		// provider-generated, aws: any pin is wrong
		{"ec2.aws.upbound.io/v1beta1", "Subnet", []string{""}, `external-name of Subnet is assigned by the cloud`},
		// pinnable kinds: bare pin fine, full ID pin wrong, no pin warned
		{"web.azure.upbound.io/v1beta1", "LinuxWebApp", []string{"my-app"}, ""},
		{"web.azure.upbound.io/v1beta1", "LinuxWebApp", []string{"/subscriptions/a/b"}, `this kind takes the bare name`},
		{"storage.azure.upbound.io/v1beta1", "Account", nil, "(external-name is name)"},
		{"s3.aws.upbound.io/v1beta1", "Bucket", nil, "(external-name is bucket)"},
		// not pinnable, unknown or config kinds: never a finding
		{"account.aws.upbound.io/v1beta1", "AlternateContact", []string{"x"}, ""},
		{"platform.example.com/v1", "XDatabase", nil, ""},
		{"azure.upbound.io/v1", "ProviderConfig", nil, ""},
	}
	for _, c := range cases {
		if got := checkPin(c.apiVersion, c.kind, c.pins, ex); !strings.Contains(got, c.want) {
			t.Errorf("checkPin(%s, %s, %q) = %q, want it to contain %q", c.apiVersion, c.kind, c.pins, got, c.want)
		}
	}
}

func TestExceptionsOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "exceptions.yaml")
	content := `
providers:
  - group: web.azure.upbound.io
    kinds:
      - kind: LinuxWebApp
        why: file wins over the dataset
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	ex, err := loadExceptions(path)
	if err != nil {
		t.Fatal(err)
	}
	// A listed kind is checked with the file's rules, not the dataset's.
	if got := checkPin("web.azure.upbound.io/v1beta1", "LinuxWebApp", []string{"/subscriptions/x"}, ex); got != "" {
		t.Errorf("override: got %q, want no finding", got)
	}
	// Other kinds in a listed group still get the plain not-pinned warning.
	if got := checkPin("web.azure.upbound.io/v1beta1", "LinuxFunctionApp", nil, ex); !strings.HasPrefix(got, notPinned) {
		t.Errorf("override: got %q, want the not-pinned warning", got)
	}
}

func TestBrokenCompositions(t *testing.T) {
	d := t.TempDir()
	comp := filepath.Join(d, "c.yaml")
	helm := filepath.Join(d, "h.yaml")
	os.WriteFile(comp, []byte("kind: Composition\nspec: [oops\n"), 0o644)
	os.WriteFile(helm, []byte("{{ if .x }}\nkind: Foo\n{{ end }}\n"), 0o644)
	if n := brokenCompositions([]string{comp + ": bad", helm + ": bad"}, d); n != 1 {
		t.Fatalf("want 1 broken Composition (Helm template ignored), got %d", n)
	}
}

func TestLintStreamUnpacksList(t *testing.T) {
	data, err := os.ReadFile("testdata/bad/compositions.yaml")
	if err != nil {
		t.Fatal(err)
	}
	want, _, _ := lintStream("x", strings.NewReader(string(data)), exceptions{})
	var items []string
	for _, d := range strings.Split(string(data), "\n---") {
		items = append(items, "- "+strings.ReplaceAll(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(d), "---")), "\n", "\n  "))
	}
	list := "apiVersion: v1\nkind: List\nitems:\n" + strings.Join(items, "\n") + "\n"
	got, _, _ := lintStream("x", strings.NewReader(list), exceptions{})
	if len(want) == 0 || len(got) != len(want) {
		t.Errorf("List gave %d findings, want %d", len(got), len(want))
	}
}

func TestBaselineSurvivesPathSpelling(t *testing.T) {
	dir := t.TempDir()
	src, _ := os.ReadFile("testdata/bad/compositions.yaml")
	comp := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(comp, src, 0o644); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(dir, "base.json")
	found, _, _ := lintStream(comp, strings.NewReader(string(src)), exceptions{})
	if n, err := writeBaseline(base, found); err != nil || n == 0 {
		t.Fatalf("writeBaseline: %d %v", n, err)
	}
	// Same file, spelled relative to the baseline's directory, from another cwd.
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(old)
	found2, _, _ := lintStream("c.yaml", strings.NewReader(string(src)), exceptions{})
	kept, known, err := applyBaseline(base, found2)
	if err != nil || known == 0 || len(kept) != 0 {
		t.Errorf("baseline ignored: kept=%d known=%d err=%v", len(kept), known, err)
	}
}
