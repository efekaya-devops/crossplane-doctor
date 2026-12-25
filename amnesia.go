package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
)

// amnesia renders every Composition as two lives of the same cluster: same
// files, another UID, starting with nothing observed. Each life then goes on,
// with its own resources fed back as observed, until nothing new appears. What
// differs between the lives did not come from Git, so a rebuilt cluster will
// not get it back.

type verdict string

const (
	vReturns     verdict = "returns"     // same identity in both lives
	vChanges     verdict = "changes"     // same identity, but its settings differ
	vLate        verdict = "late"        // same identity, but created before its name is known
	vRenamed     verdict = "renamed"     // another identity: a second resource next to the old one
	vLost        verdict = "lost"        // the ID exists only in the lost cluster and in the cloud
	vMaybeLost   verdict = "maybe-lost"  // only composed once the cloud reports a value, and then its ID is assigned by the cloud
	vUnknown     verdict = "unknown"     // cannot be told from the files
	vRegenerated verdict = "regenerated" // not a cloud resource, but its content differs (a Secret)
)

// fate is what happens to one composed resource after a rebuild.
type fate struct {
	Composition  string   `json:"composition"`
	Example      string   `json:"example"`
	Resource     string   `json:"resource"`
	Kind         string   `json:"kind"`
	ExternalName string   `json:"externalName,omitempty"`
	Verdict      verdict  `json:"verdict"`
	Why          string   `json:"why"`
	Fields       []string `json:"fields,omitempty"` // paths only, never values
	// OnlyWithLiveValues: not in the plain renders, composed only once other
	// resources report values the cloud assigns (made up here).
	OnlyWithLiveValues bool `json:"onlyWithLiveValues,omitempty"`
}

const (
	externalNameKey = "crossplane.io/external-name"
	resourceNameKey = "crossplane.io/composition-resource-name"
)

var lifeUIDs = [2]string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"}

// inLife returns the example as the cluster would hold it in one life.
func inLife(d foundDoc, claim bool, life int) foundDoc {
	u := &unstructured.Unstructured{Object: runtime.DeepCopyJSON(d.Doc)}
	_ = unstructured.SetNestedField(u.Object, lifeUIDs[life], "metadata", "uid")
	if claim {
		// Crossplane names a claim's composite <claim>-<random>.
		labels := u.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		labels["crossplane.io/claim-name"], labels["crossplane.io/claim-namespace"] = u.GetName(), u.GetNamespace()
		u.SetLabels(labels)
		u.SetName(u.GetName() + [2]string{"-aaaaa", "-bbbbb"}[life])
	}
	return foundDoc{d.File, u.Object}
}

// life is one cluster's view of a composite: its status and what it composed.
type life struct {
	status interface{}
	res    map[string]*unstructured.Unstructured
	late   map[string]bool // rendered before its external-name was known
}

// parseLife reads render output.
func parseLife(raw []byte) (*life, error) {
	l := &life{res: map[string]*unstructured.Unstructured{}, late: map[string]bool{}}
	dec := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		var doc map[string]interface{}
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			return l, nil
		} else if err != nil {
			return nil, err
		}
		u := &unstructured.Unstructured{Object: doc}
		if n := u.GetAnnotations()[resourceNameKey]; n != "" {
			l.res[n] = u
		} else if l.status == nil {
			l.status = doc["status"]
		}
	}
}

// checkUID guards the method itself: without the UID both lives are equal and
// everything would seem to come back.
func (l *life) checkUID(uid string) error {
	for n, u := range l.res {
		for _, o := range u.GetOwnerReferences() {
			if o.Controller != nil && *o.Controller && string(o.UID) != uid {
				return fmt.Errorf("crossplane render did not keep the composite's UID (resource %q), so the two lives cannot be compared", n)
			}
		}
	}
	return nil
}

// after merges the previous round: a resource that was created without an
// external-name and only has one now is late.
func (l *life) after(prev *life) *life {
	if prev != nil {
		for n, u := range l.res {
			p := prev.res[n]
			l.late[n] = prev.late[n] || p != nil && p.GetAnnotations()[externalNameKey] == "" && u.GetAnnotations()[externalNameKey] != ""
		}
	}
	return l
}

// same reports whether the round added nothing: the same resources with the
// same external-names, and the same composite status.
func (l *life) same(prev *life) bool {
	if prev == nil || len(l.res) != len(prev.res) || !reflect.DeepEqual(l.status, prev.status) {
		return false
	}
	for n, u := range l.res {
		if p := prev.res[n]; p == nil || p.GetAnnotations()[externalNameKey] != u.GetAnnotations()[externalNameKey] {
			return false
		}
	}
	return true
}

// observed is what the cluster holds after this round: the resources, live,
// with a cloud ID made from their own identity. The ID is equal in both lives
// only when the identity is, so a lost parent also shows in its children.
func (l *life) observed(uid string, rd *reads) []foundDoc {
	var out []foundDoc
	for _, u := range l.res {
		o := u.DeepCopy()
		if fp, ok, _ := unstructured.NestedMap(o.Object, "spec", "forProvider"); ok {
			fp["id"] = fakeID(o, uid)
			rd.fillAtProvider(fp)
			_ = unstructured.SetNestedMap(o.Object, fp, "status", "atProvider")
			_ = unstructured.SetNestedSlice(o.Object, []interface{}{
				map[string]interface{}{"type": "Ready", "status": "True", "reason": "Available", "lastTransitionTime": "2024-01-01T00:00:00Z"},
				map[string]interface{}{"type": "Synced", "status": "True", "reason": "ReconcileSuccess", "lastTransitionTime": "2024-01-01T00:00:00Z"},
			}, "status", "conditions")
		}
		out = append(out, foundDoc{Doc: o.Object})
	}
	return out
}

// simValue stands in for a value only the cloud knows (a principal ID, a
// hostname). It never counts as a pinned name: see judgeUnseen.
const simValue = "5ca1ab1e-0000-4000-8000-00000000d0c5"

// reads is what a Composition takes from live state: fields of its composed
// resources' status.atProvider, and fields of the composite's own status.
type reads struct {
	atProvider [][]string
	status     []string
}

var (
	readAtProvider = []*regexp.Regexp{regexp.MustCompile(`status\.atProvider\.([A-Za-z0-9_.]+)`), regexp.MustCompile(`"atProvider"((?: "[A-Za-z0-9_]+")+)`)}
	readStatus     = []*regexp.Regexp{regexp.MustCompile(`"status" "([A-Za-z0-9_]+)"`), regexp.MustCompile(`\.status\.([A-Za-z0-9_]+)`)}
)

// readsOf scans the strings of a Composition (templates included) for those
// reads. It returns nil when there are none, so such a Composition is not
// rendered a third time.
func readsOf(doc interface{}) *reads {
	rd := &reads{}
	var walk func(v interface{})
	walk = func(v interface{}) {
		switch t := v.(type) {
		case string:
			for i, re := range readAtProvider {
				for _, m := range re.FindAllStringSubmatch(t, -1) {
					if i == 1 {
						m[1] = strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(m[1]), `" "`, "."), `"`, "")
					}
					rd.atProvider = append(rd.atProvider, strings.Split(m[1], "."))
				}
			}
			for _, re := range readStatus {
				for _, m := range re.FindAllStringSubmatch(t, -1) {
					if m[1] != "atProvider" && m[1] != "conditions" && !slices.Contains(rd.status, m[1]) {
						rd.status = append(rd.status, m[1])
					}
				}
			}
		case map[string]interface{}:
			for _, c := range t {
				walk(c)
			}
		case []interface{}:
			for _, c := range t {
				walk(c)
			}
		}
	}
	walk(doc)
	if len(rd.atProvider) == 0 && len(rd.status) == 0 {
		return nil
	}
	return rd
}

// fillAtProvider adds a made-up value for every status.atProvider field the
// Composition reads and the observed resource does not have.
func (rd *reads) fillAtProvider(at map[string]interface{}) {
	if rd == nil {
		return
	}
	for _, path := range rd.atProvider {
		m := at
		for i, k := range path {
			if i == len(path)-1 {
				if _, ok := m[k]; !ok {
					m[k] = simValue
				}
			} else if c, ok := m[k].(map[string]interface{}); ok {
				m = c
			} else if _, ok := m[k]; !ok {
				c = map[string]interface{}{}
				m[k], m = c, c
			} else {
				break
			}
		}
	}
}

// fillStatus is the composite status a render wrote, plus a made-up value for
// each field the Composition reads and no render wrote.
func (rd *reads) fillStatus(written interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	if w, ok := written.(map[string]interface{}); ok {
		out = runtime.DeepCopyJSON(w)
	}
	for _, k := range rd.status {
		if _, ok := out[k]; !ok {
			out[k] = simValue
		}
	}
	return out
}

func fakeID(u *unstructured.Unstructured, uid string) string {
	name := u.GetAnnotations()[externalNameKey]
	if strings.HasPrefix(name, "/") {
		return name
	}
	if name == "" {
		name = u.GetName()
		if rec, ok := lookupRecord(u.GetAPIVersion(), u.GetKind()); !ok || !rec.Pinnable {
			name += "-" + uid // the cloud hands out another ID in every life
		}
	}
	return "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/xdoc/providers/" + apiGroup(u.GetAPIVersion()) + "/" + u.GetKind() + "/" + name
}

// judgeLives compares the two renders. xrGroups are the API groups of the
// composites, to recognise a nested one.
func judgeLives(la, lb *life, xrGroups map[string]bool) []fate {
	a, b := la.res, lb.res
	var names []string
	for n := range a {
		names = append(names, n)
	}
	for n := range b {
		if a[n] == nil {
			names = append(names, n)
		}
	}
	slices.Sort(names)

	// Kubernetes object names differ between lives by design. A reference to
	// the same composed resource is not a difference.
	byName := [2]map[string]string{{}, {}}
	for life, m := range []map[string]*unstructured.Unstructured{a, b} {
		for n, u := range m {
			byName[life][u.GetName()] = n
		}
	}

	fates := map[string]*fate{}
	regenerated := map[string]bool{}
	for _, n := range names {
		ua, ub := a[n], b[n]
		if ua == nil || ub == nil {
			u := ua
			if u == nil {
				u = ub
			}
			fates[n] = &fate{Resource: n, Kind: u.GetKind(), Verdict: vUnknown, Why: "it is only rendered in one of the two lives"}
			continue
		}
		f := &fate{Resource: n, Kind: ua.GetKind()}
		f.Fields = differences(ua.Object, ub.Object, byName)
		if isCloud(ua, xrGroups) {
			judgeIdentity(f, ua, ub, xrGroups)
		} else if len(f.Fields) == 0 {
			continue
		} else {
			f.Verdict, f.Why = vRegenerated, "its content is made up again on every new cluster"
			regenerated[n] = true
		}
		fates[n] = f
	}

	// Identity also depends on the parents in the ID template: a subnet does
	// not come back when its network has another name. Repeat for grandchildren.
	for again := true; again; {
		again = false
		for _, n := range names {
			f := fates[n]
			if f == nil || f.Verdict != vReturns || a[n] == nil {
				continue
			}
			rec, ok := lookupRecord(a[n].GetAPIVersion(), a[n].GetKind())
			if !ok {
				continue
			}
			if v, why := parentFate(rec, a[n], b[n], byName[0], fates); v != "" {
				f.Verdict, f.Why, again = v, why, true
			}
		}
	}

	var out []fate
	for _, n := range names {
		f := fates[n]
		if f == nil {
			continue
		}
		if f.Verdict == vReturns {
			for _, s := range secretRefs(a[n].Object["spec"]) {
				if r := byName[0][s]; regenerated[r] {
					f.Fields = append(f.Fields, "Secret "+strconv.Quote(r))
				}
			}
			if len(f.Fields) > 0 {
				f.Verdict, f.Why = vChanges, "it is found again, but these settings are not in Git, so the cluster tries to overwrite the live ones"
			} else if la.late[n] {
				f.Verdict, f.Why = vLate, "it is created before its external-name is known (that needs another live resource); until then the provider can try to create it again and get stuck"
			}
		}
		if f.Verdict != vChanges && f.Verdict != vRegenerated {
			f.Fields = nil
		}
		out = append(out, *f)
	}
	return out
}

// isCloud tells a managed resource (or a nested composite, which holds some)
// from plain Kubernetes objects such as Secrets.
func isCloud(u *unstructured.Unstructured, xrGroups map[string]bool) bool {
	if _, ok := lookupRecord(u.GetAPIVersion(), u.GetKind()); ok || xrGroups[apiGroup(u.GetAPIVersion())] {
		return true
	}
	_, ok, _ := unstructured.NestedMap(u.Object, "spec", "forProvider")
	return ok
}

func judgeIdentity(f *fate, ua, ub *unstructured.Unstructured, xrGroups map[string]bool) {
	rec, known := lookupRecord(ua.GetAPIVersion(), ua.GetKind())
	if !known {
		f.Verdict, f.Why = vUnknown, "the identity dataset does not cover this kind"
		if xrGroups[apiGroup(ua.GetAPIVersion())] {
			f.Why = "a nested composite; the resources inside it are not followed"
		}
		return
	}
	ea, eb := ua.GetAnnotations()[externalNameKey], ub.GetAnnotations()[externalNameKey]
	f.ExternalName = ea
	switch {
	case (ea == "") != (eb == ""):
		f.Verdict, f.Why = vUnknown, "the external-name is only set in one of the two lives"
	case ea != eb:
		f.Verdict, f.ExternalName = vRenamed, ""
		f.Why = fmt.Sprintf("its external-name is not built from Git alone (%s in one life, %s in the next)", ea, eb)
	case ea != "":
		if p := checkPinDetail(ua.GetAPIVersion(), ua.GetKind(), []string{ea}, exceptions{}); p != nil {
			f.Verdict, f.Why = vLost, p.What+"; "+p.Why
			return
		}
		f.Verdict, f.Why = vReturns, "the external-name is in Git"
	case rec.Identity == "provider-generated":
		f.Verdict = vLost
		f.Why = "the cloud assigned its ID and Git does not have it; creating it again gives a duplicate or an \"already exists\" error"
	case rec.Identity == "templated" && !rec.Pinnable && rec.IDTemplate != "" && !strings.Contains(rec.IDTemplate, "{name}"):
		f.Verdict, f.Why = vReturns, "its ID follows from its settings"
	case !rec.Pinnable:
		f.Verdict, f.Why = vUnknown, "the external-name is not set and the dataset has no simple rule for this kind"
	case ua.GetName() != ub.GetName():
		f.Verdict = vRenamed
		f.Why = "the external-name is not set, so it takes the Kubernetes name, and that is generated for each cluster"
	default:
		f.Verdict, f.Why, f.ExternalName = vReturns, "it takes its fixed Kubernetes name", ua.GetName()
	}
}

var placeholder = regexp.MustCompile(`\{([a-z0-9_]+)\}`)

// parentFate looks at the settings the cloud ID is built from.
// ponytail: follows fooRef only; a fooSelector is not resolved.
func parentFate(rec *record, ua, ub *unstructured.Unstructured, byName map[string]string, fates map[string]*fate) (verdict, string) {
	for _, m := range placeholder.FindAllStringSubmatch(rec.IDTemplate, -1) {
		field := camel(m[1])
		if field == "name" {
			continue
		}
		va, _, _ := unstructured.NestedFieldNoCopy(ua.Object, "spec", "forProvider", field)
		vb, _, _ := unstructured.NestedFieldNoCopy(ub.Object, "spec", "forProvider", field)
		if !reflect.DeepEqual(va, vb) {
			return vRenamed, field + " is part of its cloud ID and is not built from Git alone"
		}
		ref, _, _ := unstructured.NestedString(ua.Object, "spec", "forProvider", field+"Ref", "name")
		p := fates[byName[ref]]
		if ref == "" || p == nil {
			continue
		}
		switch p.Verdict {
		case vRenamed, vLost:
			return vRenamed, fmt.Sprintf("it lives inside %q, which does not come back itself", p.Resource)
		case vUnknown:
			return vUnknown, fmt.Sprintf("it lives inside %q, and that one is unknown", p.Resource)
		}
	}
	return "", ""
}

// differences lists the paths whose value differs between the lives, without
// metadata and status. It returns no values: they may be secrets.
func differences(a, b map[string]interface{}, byName [2]map[string]string) []string {
	var out []string
	var walk func(path string, inRef bool, x, y interface{})
	walk = func(path string, inRef bool, x, y interface{}) {
		if mx, ok := x.(map[string]interface{}); ok {
			if my, ok := y.(map[string]interface{}); ok {
				var keys []string
				for k := range mx {
					keys = append(keys, k)
				}
				for k := range my {
					if _, ok := mx[k]; !ok {
						keys = append(keys, k)
					}
				}
				slices.Sort(keys)
				for _, k := range keys {
					walk(path+"."+k, inRef || isRef(k), mx[k], my[k])
				}
				return
			}
		}
		if lx, ok := x.([]interface{}); ok {
			if ly, ok := y.([]interface{}); ok && len(lx) == len(ly) {
				for i := range lx {
					walk(fmt.Sprintf("%s[%d]", path, i), inRef, lx[i], ly[i])
				}
				return
			}
		}
		if reflect.DeepEqual(x, y) {
			return
		}
		if sx, ok := x.(string); ok && inRef {
			sy, _ := y.(string)
			if n := byName[0][sx]; n != "" && n == byName[1][sy] {
				return
			}
		}
		out = append(out, strings.TrimPrefix(path, "."))
	}
	skip := map[string]bool{"metadata": true, "status": true}
	for _, m := range []map[string]interface{}{a, b} {
		for k := range m {
			if !skip[k] {
				skip[k] = true
				walk("."+k, false, a[k], b[k])
			}
		}
	}
	slices.Sort(out)
	return out
}

func isRef(key string) bool {
	return strings.HasSuffix(key, "Ref") || strings.HasSuffix(key, "Refs") || strings.HasSuffix(key, "Selector")
}

// secretRefs returns the Secret names a spec reads (fooSecretRef.name).
func secretRefs(v interface{}) []string {
	var out []string
	switch t := v.(type) {
	case map[string]interface{}:
		for k, c := range t {
			if m, ok := c.(map[string]interface{}); ok && strings.HasSuffix(k, "SecretRef") {
				if n, _ := m["name"].(string); n != "" {
					out = append(out, n)
				}
			}
			out = append(out, secretRefs(c)...)
		}
	case []interface{}:
		for _, c := range t {
			out = append(out, secretRefs(c)...)
		}
	}
	slices.Sort(out)
	return out
}

// amnesiaReport is the result, and the -o json output.
type amnesiaReport struct {
	Total      int      `json:"total"`
	Returns    int      `json:"returns"`
	Resources  []fate   `json:"resources"`
	NotChecked []string `json:"notChecked"`

	notCheckedOf map[string]notChecked // by NotChecked text, for the baseline
}

type notChecked struct{ Comp, File string }

func (r amnesiaReport) ok() bool {
	return len(r.NotChecked) == 0 && !slices.ContainsFunc(r.Resources, func(f fate) bool { return f.Verdict != vReturns })
}

func runAmnesia(dir, envFile string, opts lintOptions, progress io.Writer) (amnesiaReport, error) {
	opts.RenderAll = true
	plan := planRenders(dir, opts, exceptions{}, envFile)
	jobs, xrGroups := plan.Jobs, map[string]bool{}
	plan.Jobs = nil
	for _, j := range jobs {
		api, _, _ := unstructured.NestedString(j.Comp.Doc, "spec", "compositeTypeRef", "apiVersion")
		xrGroups[apiGroup(api)] = true
		for life := range lifeUIDs {
			lj := j
			if j.Example != nil {
				d := inLife(*j.Example, j.Claim, life)
				lj.Example = &d
			}
			plan.Jobs = append(plan.Jobs, lj)
		}
	}
	lives := make([]*life, len(plan.Jobs))
	errs := make([]error, len(plan.Jobs))
	rep := amnesiaReport{Resources: []fate{}, NotChecked: []string{}, notCheckedOf: map[string]notChecked{}}
	// iterate renders the jobs in pending in parallel, feeds each result back
	// as observed state and stops when nothing changes or after max rounds. It
	// returns the jobs still changing. state holds each job's latest render;
	// rd (optional) adds made-up cloud values.
	iterate := func(pending []int, max int, state []*life, errs []error, rd []*reads) ([]int, error) {
		for round := 0; round < max && len(pending) > 0; round++ {
			sub := renderPlan{Required: plan.Required}
			for _, i := range pending {
				sub.Jobs = append(sub.Jobs, plan.Jobs[i])
			}
			again := make([]bool, len(pending))
			// Every callback touches only its own index.
			err := renderJobs(sub, "amnesia", progress, func(k int, raw []byte, err error) {
				i := pending[k]
				var l *life
				if err == nil {
					l, err = parseLife(raw)
				}
				if err == nil {
					err = l.checkUID(lifeUIDs[i%2])
				}
				if err != nil {
					errs[i] = err
					return
				}
				prev := state[i]
				state[i] = l.after(prev)
				if l.same(prev) {
					return
				}
				again[k] = true
				j := &plan.Jobs[i]
				if rd[i] != nil {
					j.Example.Doc["status"] = rd[i].fillStatus(l.status)
				} else if l.status != nil {
					j.Example.Doc["status"] = l.status
				}
				j.Observed = l.observed(lifeUIDs[i%2], rd[i])
			})
			if err != nil {
				return nil, err
			}
			var next []int
			for k, i := range pending {
				if again[k] {
					next = append(next, i)
				}
			}
			pending = next
		}
		return pending, nil
	}
	pending := make([]int, len(plan.Jobs))
	for i := range pending {
		pending[i] = i
	}
	const maxRounds = 10
	pending, err := iterate(pending, maxRounds, lives, errs, make([]*reads, len(plan.Jobs)))
	if err != nil {
		return rep, err
	}
	for _, i := range pending {
		errs[i] = fmt.Errorf("it still changes after %d rounds, so its end state is not known", maxRounds)
	}

	// Some resources are composed only once another one reports a value the
	// cloud assigns. Render once more with made-up values, in the Compositions
	// that read such values, and judge what is new. When that fails the plain
	// answer stands, with a note.
	ext, rd := slices.Clone(lives), make([]*reads, len(plan.Jobs))
	var more []int
	for i, j := range plan.Jobs {
		if j.Example == nil || lives[i] == nil || errs[i] != nil || errs[i^1] != nil {
			continue
		}
		if rd[i] = readsOf(j.Comp.Doc); rd[i] != nil {
			plan.Jobs[i].Example.Doc["status"] = rd[i].fillStatus(lives[i].status)
			plan.Jobs[i].Observed = lives[i].observed(lifeUIDs[i%2], rd[i])
			more = append(more, i)
		}
	}
	const maxExtraRounds = 2
	errs2 := make([]error, len(plan.Jobs))
	if _, err := iterate(more, maxExtraRounds, ext, errs2, rd); err != nil {
		return rep, err
	}
	var skipped []string
	for _, i := range more {
		if errs2[i] != nil || errs2[i^1] != nil {
			ext[i], ext[i^1] = lives[i], lives[i^1]
			if n := plan.Jobs[i].Name; !slices.Contains(skipped, n) {
				skipped = append(skipped, n)
			}
		}
	}
	if len(skipped) > 0 {
		fmt.Fprintln(progress, "note: the render with made-up live values failed for "+strings.Join(skipped, ", ")+", so resources that appear only later are not listed for it")
	}

	// An example that names no Composition is tried with each one; failing on
	// the wrong ones says nothing as long as one worked.
	worked := map[string]bool{}
	for i, j := range jobs {
		if j.Example != nil && errs[2*i] == nil && errs[2*i+1] == nil {
			worked[exampleID(j)] = true
		}
	}
	for i, j := range jobs {
		if err := errors.Join(errs[2*i], errs[2*i+1]); err != nil {
			text := ""
			switch {
			case j.Example == nil:
				text = j.Name + ": no example found"
			case !worked[exampleID(j)]:
				head, _ := explainRenderErr(cmp.Or(errs[2*i], errs[2*i+1]), j.Notes)
				text = j.Name + " with " + j.Label + ": " + head
			}
			if text != "" {
				rep.NotChecked = append(rep.NotChecked, text)
				rep.notCheckedOf[text] = notChecked{j.Name, j.Comp.File}
			}
			continue
		}
		for _, f := range judgeLives(lives[2*i], lives[2*i+1], xrGroups) {
			f.Composition, f.Example = j.Name, j.Label
			rep.Resources = append(rep.Resources, f)
			if f.Verdict != vRegenerated {
				rep.Total++
			}
			if f.Verdict == vReturns {
				rep.Returns++
			}
		}
		for _, f := range judgeUnseen(lives[2*i], lives[2*i+1], ext[2*i], ext[2*i+1], xrGroups) {
			f.Composition, f.Example = j.Name, j.Label
			rep.Resources = append(rep.Resources, f)
			if f.Verdict != vRegenerated {
				rep.Total++
			}
			if f.Verdict == vReturns {
				rep.Returns++
			}
		}
	}
	slices.Sort(rep.NotChecked)
	return rep, nil
}

// judgeUnseen judges the resources the made-up values brought out: not in
// either plain render, so the answers for those do not change. A name built
// from a made-up value can say nothing, and the cloud-assigned ID of a
// resource that is only composed later is "maybe": a Composition can repair it
// by taking the existing ID from the "already exists" error, which files do
// not show.
func judgeUnseen(plainA, plainB, extA, extB *life, xrGroups map[string]bool) []fate {
	if extA == plainA && extB == plainB {
		return nil
	}
	var out []fate
	for _, f := range judgeLives(extA, extB, xrGroups) {
		if plainA.res[f.Resource] != nil || plainB.res[f.Resource] != nil {
			continue
		}
		f.OnlyWithLiveValues = true
		u := extA.res[f.Resource]
		switch {
		case u != nil && (strings.Contains(u.GetName(), simValue) || strings.Contains(u.GetAnnotations()[externalNameKey], simValue)):
			f.Verdict, f.ExternalName, f.Fields = vUnknown, "", nil
			f.Why = "it is composed only once another resource reports a value the cloud assigns, and its name is built from that value, so it cannot be told from the files"
		case f.Verdict == vLost:
			f.Verdict = vMaybeLost
			f.Why = "it is composed only once another resource reports a value the cloud assigns, and the cloud assigns its ID, so a new cluster can get \"already exists\". A Composition can repair that by taking the existing ID from the error, which the files do not show; record it with --write-baseline if yours does"
		case f.Verdict != vReturns && f.Verdict != vUnknown:
			f.Why = "composed only once another resource reports a value the cloud assigns: " + f.Why
		}
		out = append(out, f)
	}
	return out
}

func exampleID(j renderJob) string {
	u := j.Example.obj()
	return j.Label + "|" + u.GetKind() + "|" + u.GetNamespace() + "/" + u.GetName()
}

func printAmnesia(w io.Writer, st style, rep amnesiaReport, list bool) {
	fmt.Fprintf(w, "%s\n", st.bold(fmt.Sprintf("If this cluster is lost and rebuilt from these files, %d of %d cloud resources come back as they were.", rep.Returns, rep.Total)))
	width := termWidth()
	for _, g := range []struct {
		v     verdict
		title string
		paint func(string) string
	}{
		{vRenamed, "Gets another name: a new resource next to the old one", st.red},
		{vLost, "ID lost: record it, or look it up in the cloud", st.red},
		{vMaybeLost, "Appears only later, ID probably lost", st.red},
		{vLate, "Comes back, but can get stuck first", st.yellow},
		{vChanges, "Comes back, but changes", st.yellow},
		{vRegenerated, "Made up again (not a cloud resource)", st.yellow},
		{vUnknown, "Unknown", st.yellow},
		{vReturns, "Comes back", st.green},
	} {
		if g.v == vReturns && !list {
			continue
		}
		first := true
		for _, f := range rep.Resources {
			if f.Verdict != g.v {
				continue
			}
			if first {
				fmt.Fprintf(w, "\n%s\n", g.paint(g.title))
				first = false
			}
			fmt.Fprintf(w, "  %s / %s (%s)  %s\n", f.Composition, f.Resource, f.Kind, st.dim(f.Example))
			why := f.Why
			if len(f.Fields) > 0 {
				why += ": " + strings.Join(f.Fields, ", ")
			}
			fmt.Fprintln(w, wrap(why, "    ", "    ", width))
		}
	}
	if len(rep.NotChecked) > 0 {
		fmt.Fprintf(w, "\n%s\n", st.yellow("Not checked"))
		for _, n := range rep.NotChecked {
			fmt.Fprintln(w, wrap(n, "  ", "    ", width))
		}
	}
	fmt.Fprintln(w, "\n"+wrap("This is a prediction from the files. The data inside the resources is not in it, and a resource that is composed only under a condition the simulated live values do not meet is not in it.", "", "", width))
}

func cmdAmnesia(args []string) int {
	fs := flag.NewFlagSet("amnesia", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	claims := fs.String("claims", "", "use the claims or composites in this directory instead of the examples")
	envFile := fs.String("env", "", "an EnvironmentConfig file to use instead of the ones found")
	format := fs.String("o", "text", "output format: text, json or github")
	baseline := fs.String("baseline", "", "ignore the answers recorded in this file; only new ones fail")
	writeBase := fs.String("write-baseline", "", "record the answers that are not \"comes back\" in this file, then exit 0")
	list := fs.Bool("list", false, "also list the resources that come back")
	var excludes multiFlag
	fs.Var(&excludes, "exclude", "leave out files or directories matching this glob (repeatable)")
	pos, err := parse(fs, args)
	if err == nil && *format != "text" && *format != "json" && *format != "github" {
		err = errors.New("unknown output format " + strconv.Quote(*format) + " (want text, json or github)")
	}
	if err != nil || len(pos) > 1 {
		return badUsage("amnesia", errOr(err, "amnesia takes one directory"))
	}
	dir := "."
	if len(pos) == 1 {
		dir = pos[0]
	}
	for _, d := range []string{dir, *claims} {
		if d == "" {
			continue
		}
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			return badUsage("amnesia", d+" is not a directory")
		}
	}
	rep, err := runAmnesia(dir, *envFile, lintOptions{Exclude: excludes, Claims: *claims}, os.Stderr)
	if err != nil {
		return fail(err)
	}
	if rep.Total == 0 {
		for _, n := range rep.NotChecked {
			fmt.Fprintln(os.Stderr, "not checked:", n)
		}
		return fail(errors.New("no cloud resources were rendered, so there is nothing to predict"))
	}
	if *writeBase != "" {
		n, werr := writeAmnesiaBaseline(*writeBase, rep)
		if werr != nil {
			return fail(werr)
		}
		fmt.Printf("recorded %d answer(s) in %s. Commit it, then run amnesia --baseline %s so only new ones fail.\n", n, *writeBase, *writeBase)
		return 0
	}
	if *baseline != "" {
		var known, gone int
		if rep, known, gone, err = applyAmnesiaBaseline(*baseline, rep); err != nil {
			return fail(err)
		}
		if known > 0 {
			fmt.Fprintf(os.Stderr, "%d answer(s) already in the baseline %s are not counted\n", known, *baseline)
		}
		if gone > 0 {
			fmt.Fprintf(os.Stderr, "%d recorded answer(s) no longer occur; run --write-baseline again to shorten %s\n", gone, *baseline)
		}
	}
	switch *format {
	case "github":
		printAmnesiaGitHub(os.Stdout, rep)
	case "json":
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return fail(err)
		}
	default:
		printAmnesia(os.Stdout, newStyle(os.Stdout), rep, *list)
	}
	if rep.ok() {
		return 0
	}
	return 1
}
