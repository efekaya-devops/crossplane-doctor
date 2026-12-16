package main

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestGitopsToolTable(t *testing.T) {
	cases := []struct {
		name              string
		annotations       map[string]interface{}
		labels            map[string]interface{}
		wantTool, wantApp string
	}{
		{"annotation", map[string]interface{}{"argocd.argoproj.io/tracking-id": "app-a:apps/Deployment:ns/x"}, nil, "ArgoCD", "app-a"},
		{"label only", nil, map[string]interface{}{"app.kubernetes.io/instance": "app-b"}, "ArgoCD (by label)", "app-b"},
		{"label with Helm managed-by", nil, map[string]interface{}{"app.kubernetes.io/instance": "app-c", "app.kubernetes.io/managed-by": "Helm"}, "", ""},
		{"flux labels", nil, map[string]interface{}{"kustomize.toolkit.fluxcd.io/name": "apps", "kustomize.toolkit.fluxcd.io/namespace": "flux-system"}, "Flux", "flux-system/apps"},
		{"nothing", nil, nil, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			meta := map[string]interface{}{"name": "x"}
			if c.annotations != nil {
				meta["annotations"] = c.annotations
			}
			if c.labels != nil {
				meta["labels"] = c.labels
			}
			tool, app := gitopsTool(&unstructured.Unstructured{Object: map[string]interface{}{"metadata": meta}})
			if tool != c.wantTool || app != c.wantApp {
				t.Errorf("got (%q, %q), want (%q, %q)", tool, app, c.wantTool, c.wantApp)
			}
		})
	}
}
