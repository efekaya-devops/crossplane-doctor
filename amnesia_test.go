package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// composedYAML is one composed resource in render output; UID and RND differ per life.
func composedYAML(res, api, kind, name, extName, spec string) string {
	ann := ""
	if extName != "" {
		ann = "\n    crossplane.io/external-name: " + extName
	}
	return fmt.Sprintf(`---
apiVersion: %s
kind: %s
metadata:
  name: %s
  annotations:
    crossplane.io/composition-resource-name: %s%s
  ownerReferences: [{apiVersion: ex.org/v1, kind: XT, name: demo, uid: UID, controller: true}]
%s
`, api, kind, name, res, ann, spec)
}

const (
	rgAPI  = "azure.upbound.io/v1beta1"
	netAPI = "network.azure.upbound.io/v1beta1"
	xrDoc  = "apiVersion: ex.org/v1\nkind: XT\nmetadata: {name: demo}\n"
)

func lifeOf(t *testing.T, n int, docs string) *life {
	t.Helper()
	r := strings.NewReplacer("UID", lifeUIDs[n], "RND", []string{"s3cretA", "s3cretB"}[n])
	l, err := parseLife([]byte(xrDoc + r.Replace(docs)))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func judge(t *testing.T, docs string) map[string]fate {
	t.Helper()
	out := map[string]fate{}
	for _, f := range judgeLives(lifeOf(t, 0, docs), lifeOf(t, 1, docs), map[string]bool{"ex.org": true}) {
		out[f.Resource] = f
	}
	return out
}

func TestAmnesiaVerdicts(t *testing.T) {
	loc := "spec: {forProvider: {location: westeurope}}"
	for _, c := range []struct {
		name, docs string
		want       verdict
	}{
		{"pinned in Git", composedYAML("r", rgAPI, "ResourceGroup", "demo-UID", "rg-demo", loc), vReturns},
		{"fixed kubernetes name", composedYAML("r", rgAPI, "ResourceGroup", "rg-demo", "", loc), vReturns},
		{"generated kubernetes name", composedYAML("r", rgAPI, "ResourceGroup", "demo-UID", "", loc), vRenamed},
		{"pin with a random part", composedYAML("r", rgAPI, "ResourceGroup", "x", "rg-RND", loc), vRenamed},
		{"cloud-assigned ID", composedYAML("r", netAPI, "SubnetNetworkSecurityGroupAssociation", "x", "", "spec: {forProvider: {}}"), vLost},
		{"cloud-assigned ID, pinned", composedYAML("r", netAPI, "SubnetNetworkSecurityGroupAssociation", "x", "/subscriptions/0/a", "spec: {forProvider: {}}"), vReturns},
		{"pin in the wrong format", composedYAML("r", netAPI, "SubnetNetworkSecurityGroupAssociation", "x", "bare-name", "spec: {forProvider: {}}"), vLost},
		{"setting with a random part", composedYAML("r", rgAPI, "ResourceGroup", "x", "rg-demo", "spec: {forProvider: {location: westeurope, tags: {k: RND}}}"), vChanges},
		{"parent name in the ID", composedYAML("r", netAPI, "Subnet", "x", "snet", "spec: {forProvider: {virtualNetworkName: vnet-RND}}"), vRenamed},
		{"kind outside the dataset", composedYAML("r", "foo.example.org/v1", "Thing", "x", "thing", "spec: {forProvider: {}}"), vUnknown},
		{"nested composite", composedYAML("r", "ex.org/v1", "XOther", "x", "", "spec: {}"), vUnknown},
		{"random Secret", composedYAML("r", "v1", "Secret", "pw", "", "data: {password: RND}"), vRegenerated},
	} {
		if got := judge(t, c.docs)["r"]; got.Verdict != c.want {
			t.Errorf("%s: got %q (%s), want %q", c.name, got.Verdict, got.Why, c.want)
		}
	}
}

func TestAmnesiaPlainObjectIsNotCounted(t *testing.T) {
	if got := judge(t, composedYAML("r", "v1", "ConfigMap", "c", "", "data: {a: b}")); len(got) != 0 {
		t.Errorf("a stable ConfigMap should not be reported: %v", got)
	}
}

func TestAmnesiaFollowsParentsAndReferences(t *testing.T) {
	vnet := func(ext string) string {
		return composedYAML("vnet", netAPI, "VirtualNetwork", "demo-UID", ext, "spec: {forProvider: {location: westeurope}}")
	}
	subnet := composedYAML("subnet", netAPI, "Subnet", "snet-UID", "snet", "spec: {forProvider: {virtualNetworkNameRef: {name: demo-UID}}}")

	// The Kubernetes name in the reference differs, but it is the same object.
	if got := judge(t, vnet("vnet")+subnet)["subnet"]; got.Verdict != vReturns {
		t.Errorf("subnet of a pinned network: got %q (%s)", got.Verdict, got.Why)
	}
	if got := judge(t, vnet("")+subnet)["subnet"]; got.Verdict != vRenamed || !strings.Contains(got.Why, "vnet") {
		t.Errorf("subnet of a renamed network: got %q (%s)", got.Verdict, got.Why)
	}
}

func TestAmnesiaNeverShowsSecretValues(t *testing.T) {
	docs := composedYAML("pw", "v1", "Secret", "pw", "", "data: {password: RND}") +
		composedYAML("db", rgAPI, "ResourceGroup", "x", "rg", "spec: {forProvider: {plain: RND, adminPasswordSecretRef: {name: pw, key: password}}}")
	got := judge(t, docs)
	if f := got["db"]; f.Verdict != vChanges || !strings.Contains(strings.Join(f.Fields, " "), `Secret "pw"`) {
		t.Errorf("a resource that reads a regenerated Secret should change: %+v", f)
	}
	rep := amnesiaReport{Total: 1, Resources: []fate{got["pw"], got["db"]}}
	var text bytes.Buffer
	printAmnesia(&text, style{}, rep, true)
	js, _ := json.Marshal(rep)
	if all := text.String() + string(js); strings.Contains(all, "s3cret") || !strings.Contains(all, "data.password") {
		t.Errorf("output must name the field and never the value:\n%s", all)
	}
}

func TestAmnesiaLateName(t *testing.T) {
	const kind = "SubnetNetworkSecurityGroupAssociation"
	early, later := composedYAML("r", netAPI, kind, "x", "", "spec: {forProvider: {}}"), composedYAML("r", netAPI, kind, "x", "/subscriptions/0/a", "spec: {forProvider: {}}")
	var ls [2]*life
	for n := range ls {
		first := lifeOf(t, n, early)
		second := lifeOf(t, n, later).after(first)
		if second.same(first) {
			t.Fatal("a new external-name must lead to another round")
		}
		ls[n] = lifeOf(t, n, later).after(second) // stays late once it settles
		if !ls[n].same(second) {
			t.Fatal("an equal round must settle")
		}
	}
	if got := judgeLives(ls[0], ls[1], nil)[0]; got.Verdict != vLate {
		t.Errorf("got %q, want late", got.Verdict)
	}
}

func TestAmnesiaObservedIDFollowsIdentity(t *testing.T) {
	id := func(n int, docs string) string {
		o := lifeOf(t, n, docs).observed(lifeUIDs[n], nil)[0].Doc
		return o["status"].(map[string]interface{})["atProvider"].(map[string]interface{})["id"].(string)
	}
	pinned := composedYAML("r", netAPI, "Subnet", "x-UID", "snet", "spec: {forProvider: {}}")
	if id(0, pinned) != id(1, pinned) {
		t.Error("a pinned resource keeps its cloud ID")
	}
	lost := composedYAML("r", netAPI, "SubnetNetworkSecurityGroupAssociation", "x", "", "spec: {forProvider: {}}")
	if id(0, lost) == id(1, lost) {
		t.Error("a cloud-assigned ID must differ between lives")
	}
}

func TestAmnesiaRefusesLostUID(t *testing.T) {
	l := lifeOf(t, 0, composedYAML("r", rgAPI, "ResourceGroup", "x", "rg", "spec: {forProvider: {}}"))
	if err := l.checkUID(lifeUIDs[0]); err != nil {
		t.Errorf("same UID: %v", err)
	}
	if l.checkUID(lifeUIDs[1]) == nil {
		t.Error("a render without the composite's UID must be an error")
	}
}

func TestInLife(t *testing.T) {
	src := foundDoc{Doc: map[string]interface{}{"metadata": map[string]interface{}{"name": "db"}}}
	a, b := inLife(src, true, 0).obj(), inLife(src, true, 1).obj()
	if a.GetUID() == b.GetUID() || a.GetName() == b.GetName() {
		t.Error("a claim's composite gets another UID and name in each life")
	}
	if c := inLife(src, false, 1).obj(); c.GetName() != "db" {
		t.Errorf("a composite in Git keeps its name, got %q", c.GetName())
	}
	if len(src.Doc["metadata"].(map[string]interface{})) != 1 {
		t.Error("the source document was changed")
	}
}

func TestPlanRendersForAmnesia(t *testing.T) {
	dir, claims := t.TempDir(), t.TempDir()
	comp := func(name string) string {
		return "apiVersion: apiextensions.crossplane.io/v1\nkind: Composition\nmetadata: {name: " + name + "}\nspec: {compositeTypeRef: {apiVersion: ex.org/v1, kind: XT}, pipeline: []}\n---\n"
	}
	xrd := "apiVersion: apiextensions.crossplane.io/v2\nkind: CompositeResourceDefinition\nmetadata: {name: xts.ex.org}\nspec: {group: ex.org, names: {kind: XT}, defaultCompositionRef: {name: b}}\n---\n"
	write := func(d, f, s string) {
		if err := os.WriteFile(filepath.Join(d, f), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(dir, "all.yaml", comp("a")+comp("b")+xrd+"apiVersion: ex.org/v1\nkind: XT\nmetadata: {name: example}\n")
	write(claims, "real.yaml", "apiVersion: ex.org/v1\nkind: XT\nmetadata: {name: real}\n")

	names := func(o lintOptions) (out []string) {
		for _, j := range planRenders(dir, o, exceptions{}, "").Jobs {
			if j.Example != nil {
				out = append(out, j.Name+"="+j.Example.obj().GetName())
			}
		}
		return
	}
	if got := names(lintOptions{}); len(got) != 0 {
		t.Errorf("lint renders only what it cannot read, got %v", got)
	}
	if got := fmt.Sprint(names(lintOptions{RenderAll: true})); got != "[b=example]" {
		t.Errorf("the XRD's default Composition should be used, got %v", got)
	}
	if got := fmt.Sprint(names(lintOptions{RenderAll: true, Claims: claims})); got != "[b=real]" {
		t.Errorf("--claims should replace the examples, got %v", got)
	}
}

func TestReadsOf(t *testing.T) {
	doc := map[string]interface{}{"spec": []interface{}{
		"fromFieldPath: status.atProvider.identity.principalId",
		`{{- $i := dig "resource" "status" "atProvider" "vaultUri" "" $kv }}`,
		`{{- $p := dig "status" "webAppPrincipalId" "" $xr }}{{ $xr.status.vmId }}{{ dig "status" "conditions" "" $xr }}`,
		"toFieldPath: status.written",
	}}
	rd := readsOf(doc)
	if got := fmt.Sprint(rd.atProvider); got != "[[identity principalId] [vaultUri]]" {
		t.Errorf("atProvider reads: %s", got)
	}
	if got := fmt.Sprint(rd.status); got != "[webAppPrincipalId vmId]" {
		t.Errorf("status reads: %s (conditions and atProvider are not composite fields, a write is not a read)", got)
	}
	if readsOf(map[string]interface{}{"a": "status.written", "b": "nothing"}) != nil {
		t.Error("a Composition that reads no live value is not rendered again")
	}
}

func TestSimulatedValues(t *testing.T) {
	rd := &reads{atProvider: [][]string{{"identity", "principalId"}, {"fqdn"}}, status: []string{"principalId", "kept"}}
	at := map[string]interface{}{"fqdn": "real", "identity": map[string]interface{}{"type": "SystemAssigned"}}
	rd.fillAtProvider(at)
	if at["fqdn"] != "real" || at["identity"].(map[string]interface{})["principalId"] != simValue || at["identity"].(map[string]interface{})["type"] != "SystemAssigned" {
		t.Errorf("atProvider: %v", at)
	}
	st := rd.fillStatus(map[string]interface{}{"kept": "written"})
	if st["kept"] != "written" || st["principalId"] != simValue {
		t.Errorf("status: %v", st)
	}
	o := lifeOf(t, 0, composedYAML("r", netAPI, "Subnet", "x", "snet", "spec: {forProvider: {}}")).observed(lifeUIDs[0], rd)[0].Doc
	if got := o["status"].(map[string]interface{})["atProvider"].(map[string]interface{})["fqdn"]; got != simValue {
		t.Errorf("observed resource lacks the made-up value: %v", got)
	}
}

func TestAmnesiaUnseen(t *testing.T) {
	loc := "spec: {forProvider: {}}"
	plain := composedYAML("rg", rgAPI, "ResourceGroup", "rg-demo", "", "spec: {forProvider: {location: westeurope}}")
	unseen := func(extra string) map[string]fate {
		out := map[string]fate{}
		fs := judgeUnseen(lifeOf(t, 0, plain), lifeOf(t, 1, plain), lifeOf(t, 0, plain+extra), lifeOf(t, 1, plain+extra), map[string]bool{"ex.org": true})
		for _, f := range fs {
			out[f.Resource] = f
		}
		return out
	}
	assoc := composedYAML("assoc", netAPI, "SubnetNetworkSecurityGroupAssociation", "x", "", loc)
	if f := unseen(assoc)["assoc"]; f.Verdict != vMaybeLost || !f.OnlyWithLiveValues || !strings.Contains(f.Why, "already exists") {
		t.Errorf("cloud-assigned ID that appears later: %+v", f)
	}
	if _, ok := unseen(assoc)["rg"]; ok {
		t.Error("a resource of the plain render must not be judged again")
	}
	if f := unseen(composedYAML("a", netAPI, "SubnetNetworkSecurityGroupAssociation", "x", "/subscriptions/0/a", loc))["a"]; f.Verdict != vReturns {
		t.Errorf("pinned in Git: %+v", f)
	}
	if f := unseen(composedYAML("a", netAPI, "SubnetNetworkSecurityGroupAssociation", "x", "/subscriptions/0/"+simValue, loc))["a"]; f.Verdict != vUnknown {
		t.Errorf("a name from a made-up value must never come back: %+v", f)
	}
	if f := unseen(composedYAML("a", rgAPI, "ResourceGroup", "rg-"+simValue, "", loc))["a"]; f.Verdict != vUnknown {
		t.Errorf("a Kubernetes name from a made-up value: %+v", f)
	}
	same := lifeOf(t, 0, plain)
	if judgeUnseen(same, same, same, same, nil) != nil {
		t.Error("nothing rendered again, nothing new")
	}
}
