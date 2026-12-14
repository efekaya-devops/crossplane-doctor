package main

import (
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
			`Composition webapp step "resources" resource "storage" (Account): crossplane.io/external-name is not pinned`,
			`Composition webapp step "resources" resource "app" (LinuxFunctionApp): external-name is pinned to a plain field copy`,
			`Composition legacy-network resource "vnet" (VirtualNetwork): crossplane.io/external-name is not pinned`,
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

func TestExceptionsLookup(t *testing.T) {
	ex, _ := loadExceptions("")
	if in, k := ex.lookup("web.azure.upbound.io/v1beta1", "LinuxFunctionApp"); !in || k == nil || k.IDPrefix != "/subscriptions/" {
		t.Errorf("LinuxFunctionApp: in=%v kind=%v", in, k)
	}
	if in, k := ex.lookup("azure.upbound.io/v1beta1", "ResourceGroup"); !in || k != nil {
		t.Errorf("ResourceGroup: in=%v kind=%v", in, k)
	}
	if in, _ := ex.lookup("notazure.upbound.io/v1", "X"); in {
		t.Error("suffix match must respect the dot boundary")
	}
}
