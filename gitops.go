package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// origin says who manages an object: a GitOps tool, and the Composition that built it.
type origin struct {
	Tool        string // "ArgoCD", "Flux", or ""
	App         string // application / kustomization name
	Composition string
	CompRes     string // the resource's name inside the Composition
	XR          string // composite resource that owns it
	XRTool      string // GitOps tool that manages the composite resource
	XRApp       string
	CompApp     string // ArgoCD application that manages the Composition itself
}

// gitopsTool reads a GitOps tool's marks from an object.
func gitopsTool(u *unstructured.Unstructured) (tool, app string) {
	if id := u.GetAnnotations()["argocd.argoproj.io/tracking-id"]; id != "" {
		app, _, _ = strings.Cut(id, ":")
		return "ArgoCD", app
	}
	l := u.GetLabels()
	if n := l["kustomize.toolkit.fluxcd.io/name"]; n != "" {
		return "Flux", l["kustomize.toolkit.fluxcd.io/namespace"] + "/" + n
	}
	if n := l["helm.toolkit.fluxcd.io/name"]; n != "" {
		return "Flux", l["helm.toolkit.fluxcd.io/namespace"] + "/" + n
	}
	// ArgoCD with resourceTrackingMethod: label. Helm sets the same instance label, so it is a weaker signal.
	if n := l["app.kubernetes.io/instance"]; n != "" && l["app.kubernetes.io/managed-by"] != "Helm" {
		return "ArgoCD (by label)", n
	}
	return "", ""
}

// findOrigin looks at the object, and, when Crossplane built it, at the
// composite resource that owns it and the Composition that XR uses. Lookups
// that fail leave the field empty.
func findOrigin(ctx context.Context, c clusterInfo, dc dynamic.Interface, u *unstructured.Unstructured) origin {
	o := origin{CompRes: u.GetAnnotations()["crossplane.io/composition-resource-name"]}
	o.Tool, o.App = gitopsTool(u)
	for _, ref := range u.GetOwnerReferences() {
		if ref.Controller == nil || !*ref.Controller {
			continue
		}
		gv, err := schema.ParseGroupVersion(ref.APIVersion)
		if err != nil || c.disc == nil {
			break
		}
		list, err := c.disc.ServerResourcesForGroupVersion(ref.APIVersion)
		if err != nil {
			break
		}
		for _, r := range list.APIResources {
			if r.Kind != ref.Kind || strings.Contains(r.Name, "/") {
				continue
			}
			client := dc.Resource(gv.WithResource(r.Name))
			var xr *unstructured.Unstructured
			if r.Namespaced {
				xr, err = client.Namespace(u.GetNamespace()).Get(ctx, ref.Name, metav1.GetOptions{})
			} else {
				xr, err = client.Get(ctx, ref.Name, metav1.GetOptions{})
			}
			if err != nil && !apierrors.IsNotFound(err) {
				break
			}
			if err == nil {
				o.XR = ref.Kind + "/" + ref.Name
				o.XRTool, o.XRApp = gitopsTool(xr)
				for _, path := range [][]string{{"spec", "compositionRef", "name"}, {"spec", "crossplane", "compositionRef", "name"}} {
					if n, _, _ := unstructured.NestedString(xr.Object, path...); n != "" {
						o.Composition = n
					}
				}
			}
			break
		}
		break
	}
	if o.XRTool != "" && o.Composition != "" {
		o.CompApp = compositionApp(ctx, dc, o.Composition)
	}
	return o
}

// compositionApp names the ArgoCD application that manages the Composition.
// Any lookup failure (forbidden, not found) gives "".
func compositionApp(ctx context.Context, dc dynamic.Interface, name string) string {
	comp, err := dc.Resource(schema.GroupVersionResource{Group: "apiextensions.crossplane.io", Version: "v1", Resource: "compositions"}).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	return argoApp(comp)
}

// argoApp returns the ArgoCD application of an object, or "".
func argoApp(u *unstructured.Unstructured) string {
	if tool, app := gitopsTool(u); strings.HasPrefix(tool, "ArgoCD") {
		return app
	}
	return ""
}

func (o origin) any() bool { return o.Tool != "" || o.Composition != "" || o.XRTool != "" }

// printOrigin explains how a live fix relates to Git.
func printOrigin(w io.Writer, st style, o origin, rec *record) {
	if !o.any() {
		return
	}
	width := termWidth()
	fmt.Fprintln(w)
	if !verbose {
		if o.Tool != "" {
			fmt.Fprintln(w, wrap(fmt.Sprintf("%s manages this object (%s): a live change can be reverted. Fix live first, then in Git.", o.Tool, o.App), st.yellow("!")+" ", "  ", width))
		}
		if o.Composition != "" && (rec == nil || rec.Pinnable) {
			fmt.Fprintln(w, wrap("Built by Composition "+o.Composition+". To stop it happening again, fix it in Git too: "+progName()+" lint --diff", "  ", "  ", width))
		}
		return
	}
	fmt.Fprintln(w, st.bold("Git"))
	if o.Tool != "" {
		fmt.Fprintln(w, wrap(fmt.Sprintf("%s manages this object (%s). If Git sets crossplane.io/external-name, a live change can be reverted by self-heal or show as out of sync. A value Git does not set stays.", o.Tool, o.App), "  "+st.yellow("!")+" ", "    ", width))
	}
	if o.Composition != "" {
		by := "Composition " + o.Composition
		if o.CompRes != "" {
			by += ", resource " + o.CompRes
		}
		fmt.Fprintln(w, wrap("Built by "+by+" (through "+o.XR+")."+managedXR(o), "  - ", "    ", width))
		if o.XRTool != "" && o.CompApp != "" {
			fmt.Fprintln(w, wrap("The Composition itself is managed by ArgoCD ("+o.CompApp+").", "  - ", "    ", width))
		}
		if rec != nil && !rec.Pinnable {
			fmt.Fprintln(w, wrap("This kind's ID is assigned by the cloud, so it cannot be pinned in Git: the live annotation is the only place for it.", "  - ", "    ", width))
		} else {
			fmt.Fprintln(w, wrap("To stop it happening again, fix it in Git too: in the repo that holds that Composition, run "+progName()+" lint --diff to see it, lint --fix --apply to write it, and merge. Fix live first; the pin writes the same name the provider used, so the two agree.", "  - ", "    ", width))
		}
	}
}

func managedXR(o origin) string {
	if o.XRTool == "" {
		return ""
	}
	return fmt.Sprintf(" The composite resource is managed by %s (%s).", o.XRTool, o.XRApp)
}
