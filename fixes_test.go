package main

import (
	"errors"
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
	if msg := clusterErr(apierrors.NewForbidden(gr, "", errors.New("no")), "context x").Error(); !strings.Contains(msg, "not allowed") {
		t.Errorf("forbidden: %s", msg)
	}
	if msg := clusterErr(errors.New("dial tcp: no such host"), "context x, https://h").Error(); !strings.Contains(msg, "cannot reach the cluster (context x, https://h)") || !strings.Contains(msg, "--context") {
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
