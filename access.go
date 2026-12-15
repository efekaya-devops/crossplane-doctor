package main

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// canI asks the API server whether the current user may do verb on the
// resource (the same check as `kubectl auth can-i`). ok is false when the
// check itself could not be made, so callers should not warn on it.
func canI(ctx context.Context, dc dynamic.Interface, verb string, gvr schema.GroupVersionResource, ns, name string) (allowed, ok bool) {
	review := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "authorization.k8s.io/v1",
		"kind":       "SelfSubjectAccessReview",
		"spec": map[string]interface{}{"resourceAttributes": map[string]interface{}{
			"verb": verb, "group": gvr.Group, "resource": gvr.Resource, "namespace": ns, "name": name,
		}},
	}}
	out, err := dc.Resource(schema.GroupVersionResource{Group: "authorization.k8s.io", Version: "v1", Resource: "selfsubjectaccessreviews"}).
		Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return false, false
	}
	allowed, found, _ := unstructured.NestedBool(out.Object, "status", "allowed")
	return allowed, found
}
