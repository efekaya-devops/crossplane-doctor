package main

import (
	"fmt"
	"testing"
)

func TestObjectKinds(t *testing.T) {
	text := `
apiVersion: a.azure.upbound.io/v1beta1
metadata:
  kind: NotThis
kind: Plain
---
- kind: KindFirst
  apiVersion: b.azure.upbound.io/v1beta1
- apiVersion: c.azure.upbound.io/v1beta1 # note
  spec: {}
  kind: "Quoted"
- apiVersion: no.azure.upbound.io/v1beta1
- kind: Other
template: |
  apiVersion: d.azure.upbound.io/v1beta1
  {{- if .x }}
  # comment
  {{- end }}
  kind: Templated
  ---
  apiVersion: {{ .api }}
  kind: Unknown
  ---
  apiVersion: e.azure.upbound.io/v1beta1
  kind: {{ .kind }}
`
	pairs, templated := objectKinds(text)
	want := "[[a.azure.upbound.io/v1beta1 Plain] [b.azure.upbound.io/v1beta1 KindFirst] [c.azure.upbound.io/v1beta1 Quoted] [d.azure.upbound.io/v1beta1 Templated]]"
	if fmt.Sprint(pairs) != want || templated != 2 {
		t.Errorf("got %v, %d templated", pairs, templated)
	}
}

func TestCompareKind(t *testing.T) {
	for _, c := range []struct{ api, kind, status string }{
		{"keyvault.azure.upbound.io/v1beta1", "Vault", "version-gone"}, // read from the CRD of provider-azure v3.0.0
		{"keyvault.azure.upbound.io/v1beta2", "Vault", "newer"},
		{"keyvault.azure.m.upbound.io/v1beta1", "Vault", "newer"},
		{"keyvault.azure.m.upbound.io/v1beta2", "Vault", "ok"},
		{"web.azure.upbound.io/v1beta1", "StaticSite", "gone"},
		{"ec2.aws.upbound.io/v1beta1", "VPC", "ok"},
		{"azure.upbound.io/v1beta1", "ProviderConfig", ""},
		{"groups.azuread.upbound.io/v1beta1", "Group", ""},
		{"apps/v1", "Deployment", ""},
	} {
		u, _ := compareKind(c.api, c.kind)
		if u.Status != c.status {
			t.Errorf("%s %s: got %q, want %q", c.api, c.kind, u.Status, c.status)
		}
	}
	if !newerVersion("v1", "v1beta2") || !newerVersion("v1beta10", "v1beta2") || newerVersion("v1alpha9", "v1beta1") {
		t.Error("version order")
	}
}
