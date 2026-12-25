package main

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// Two claims of different kinds can get the same composed object name. If two
// Compositions derive that name from the composite's name, we render all of
// them under one shared name and namespace and compare what comes out.

const (
	clashName      = "xdocclash"
	clashNamespace = "xdoc-clash" // when no example has a namespace
)

// clashSet is what one Composition composed under the shared name.
type clashSet struct {
	Comp, File, Via string
	Composite       string // group/kind of the composite: two of one kind cannot clash
	Res             map[string]*unstructured.Unstructured
}

func objKey(u *unstructured.Unstructured) string {
	return strings.Join([]string{apiGroup(u.GetAPIVersion()), u.GetKind(), u.GetNamespace(), u.GetName()}, "/")
}

// cloudKey is the same cloud resource as seen by a managed resource: group, kind, external-name.
func cloudKey(u *unstructured.Unstructured) string {
	n := u.GetAnnotations()[externalNameKey]
	if _, managed, _ := unstructured.NestedMap(u.Object, "spec", "forProvider"); !managed || n == "" {
		return ""
	}
	return strings.Join([]string{apiGroup(u.GetAPIVersion()), u.GetKind(), n}, "/")
}

// findClashes returns one finding per Composition and composed resource that
// shares its object name or external-name with a Composition of another composite kind.
func findClashes(sets []clashSet) []lintFinding {
	var out []lintFinding
	for _, s := range sets {
		names := make([]string, 0, len(s.Res))
		for n := range s.Res {
			names = append(names, n)
		}
		slices.Sort(names)
		for _, n := range names {
			u := s.Res[n]
			same, cloud := map[string]bool{}, map[string]bool{}
			for _, o := range sets {
				if o.Composite == s.Composite {
					continue
				}
				for on, ou := range o.Res {
					who := o.Comp + "/" + on
					if u.GetName() != "" && objKey(u) == objKey(ou) {
						same[who] = true
					} else if k := cloudKey(u); k != "" && k == cloudKey(ou) {
						cloud[who] = true
					}
				}
			}
			if len(same) == 0 && len(cloud) == 0 {
				continue
			}
			p := &pinProblem{Rule: "name-clash"}
			var what, why []string
			if len(same) > 0 {
				what = append(what, fmt.Sprintf("%s %q is also composed by %s", u.GetKind(), u.GetName(), joinSet(same)))
				why = append(why, "the object name is the same, so Crossplane refuses the second claim because the object already belongs to the first")
			}
			if len(cloud) > 0 {
				what = append(what, fmt.Sprintf("%s has the same external-name %q as %s", u.GetKind(), u.GetAnnotations()[externalNameKey], joinSet(cloud)))
				why = append(why, "two objects manage one cloud resource, and deleting one claim deletes it for both")
			}
			p.What = fmt.Sprintf("with one name for both claims, %s (shared name %s)", strings.Join(what, "; "), clashName)
			p.Why = strings.Join(why, "; ")
			p.Fix = "Make the name depend on the composite kind or add a suffix. If the sharing is on purpose, record it in a baseline."
			p.Text = p.What + ". " + p.Why + "."
			out = append(out, lintFinding{File: s.File, Where: n, Kind: u.GetKind(), Msg: p.Text, Comp: s.Comp, Res: n, Via: s.Via, Prob: p})
		}
	}
	return out
}

func joinSet(m map[string]bool) string {
	l := make([]string, 0, len(m))
	for k := range m {
		l = append(l, k)
	}
	slices.Sort(l)
	return strings.Join(l, ", ")
}

// lintClashes renders every Composition with its example under one shared
// name and namespace and compares the results. A render that fails is only noted.
func lintClashes(dir string, opts lintOptions, ex exceptions, envFile string, progress io.Writer) (findings []lintFinding, notes []string, err error) {
	opts.RenderAll = true
	plan := planRenders(dir, opts, ex, envFile)
	// The namespace most examples already use, so lookups the Compositions
	// make in it (a resource group guard, for example) still find their objects.
	ns, count := clashNamespace, map[string]int{}
	for _, j := range plan.Jobs {
		if j.Example != nil && j.Example.obj().GetNamespace() != "" {
			count[j.Example.obj().GetNamespace()]++
		}
	}
	for n, c := range count {
		if c > count[ns] || c == count[ns] && n < ns {
			ns = n
		}
	}
	for i := range plan.Jobs {
		if e := plan.Jobs[i].Example; e != nil {
			u := &unstructured.Unstructured{Object: runtime.DeepCopyJSON(e.Doc)}
			u.SetName(clashName)
			if u.GetNamespace() != "" {
				u.SetNamespace(ns)
			}
			plan.Jobs[i].Example = &foundDoc{e.File, u.Object}
		}
	}
	lives := make([]*life, len(plan.Jobs))
	errs := make([]error, len(plan.Jobs))
	err = renderJobs(plan, "--clashes", progress, func(i int, raw []byte, err error) {
		if err == nil {
			lives[i], err = parseLife(raw)
		}
		errs[i] = err
	})
	if err != nil {
		return nil, nil, err
	}
	byComp := map[string]*clashSet{}
	var order []string
	for i, j := range plan.Jobs {
		s := byComp[j.Name]
		if s == nil {
			api, _, _ := unstructured.NestedString(j.Comp.Doc, "spec", "compositeTypeRef", "apiVersion")
			kind, _, _ := unstructured.NestedString(j.Comp.Doc, "spec", "compositeTypeRef", "kind")
			s = &clashSet{Comp: j.Name, File: j.Comp.File, Via: j.Label, Composite: apiGroup(api) + "/" + kind, Res: map[string]*unstructured.Unstructured{}}
			byComp[j.Name] = s
			order = append(order, j.Name)
		}
		if errs[i] == nil && lives[i] != nil {
			s.Via = j.Label
			for n, u := range lives[i].res {
				if s.Res[n] == nil {
					s.Res[n] = u
				}
			}
		}
	}
	var sets []clashSet
	for _, name := range order {
		s := byComp[name]
		worked := false
		for i, j := range plan.Jobs {
			worked = worked || j.Name == name && errs[i] == nil && lives[i] != nil
		}
		if !worked {
			why := "no example found"
			for i, j := range plan.Jobs {
				if j.Name == name && errs[i] != nil && j.Example != nil {
					why, _ = explainRenderErr(errs[i], j.Notes)
					break
				}
			}
			notes = append(notes, "name-clash: "+name+" not checked, it could not be rendered under the shared name ("+why+")")
			continue
		}
		sets = append(sets, *s)
	}
	return findClashes(sets), notes, nil
}
