package main

import (
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var now = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func ts(ago time.Duration) string { return now.Add(-ago).Format(time.RFC3339) }

func mr(ann map[string]string, conds ...map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "nop.crossplane.io/v1alpha1", "kind": "NopResource",
		"metadata": map[string]interface{}{"name": "demo"},
	}}
	u.SetAnnotations(ann)
	u.SetCreationTimestamp(metav1.NewTime(now.Add(-48 * time.Hour)))
	var cs []interface{}
	for _, c := range conds {
		cs = append(cs, c)
	}
	if cs != nil {
		_ = unstructured.SetNestedSlice(u.Object, cs, "status", "conditions")
	}
	return u
}

func cond(typ, status string, ago time.Duration) map[string]interface{} {
	return map[string]interface{}{"type": typ, "status": status, "reason": "ReconcileError", "message": "boom", "lastTransitionTime": ts(ago)}
}

func codes(p []problem) string {
	var s []string
	for _, x := range p {
		s = append(s, x.Code)
	}
	return strings.Join(s, ",")
}

func TestClassify(t *testing.T) {
	deleting := mr(nil, cond("Ready", "True", time.Hour))
	deleting.SetDeletionTimestamp(&metav1.Time{Time: now.Add(-20 * time.Minute)})
	deleting.SetFinalizers([]string{"finalizer.managedresource.crossplane.io"})
	paused := mr(map[string]string{annPaused: "true"}, cond("Ready", "True", time.Hour))
	paused.SetDeletionTimestamp(&metav1.Time{Time: now.Add(-20 * time.Minute)})
	freshDelete := mr(nil, cond("Ready", "True", time.Hour))
	freshDelete.SetDeletionTimestamp(&metav1.Time{Time: now.Add(-time.Minute)})

	cases := []struct {
		name string
		u    *unstructured.Unstructured
		want string
	}{
		{"healthy", mr(nil, cond("Ready", "True", time.Hour), cond("Synced", "True", time.Hour)), ""},
		{"stale failed annotation on a Ready resource", mr(map[string]string{annFailed: ts(time.Hour)}, cond("Ready", "True", time.Hour)), ""},
		{"failed, nothing after it", mr(map[string]string{annFailed: ts(time.Minute)}, cond("Ready", "False", time.Minute)), "create-failed"},
		{"failed, then succeeded", mr(map[string]string{annFailed: ts(time.Hour), annSucceeded: ts(time.Minute)}, cond("Ready", "False", time.Minute)), ""},
		{"failed before an older success", mr(map[string]string{annSucceeded: ts(time.Hour), annFailed: ts(time.Minute)}, cond("Synced", "False", time.Hour)), "create-failed,not-synced"},
		{"pending with no result", mr(map[string]string{annPending: ts(time.Hour)}), "create-pending,no-status"},
		{"pending, still young", mr(map[string]string{annPending: ts(time.Minute)}, cond("Ready", "False", time.Minute)), ""},
		{"pending then succeeded", mr(map[string]string{annPending: ts(time.Hour), annSucceeded: ts(time.Hour)}, cond("Ready", "True", time.Hour)), ""},
		{"not ready for long", mr(nil, cond("Ready", "False", time.Hour)), "not-ready"},
		{"deleting for long", deleting, "deleting"},
		{"deleting just now", freshDelete, ""},
		{"deleting while paused", paused, "deleting,paused"},
		{"paused, not deleting", mr(map[string]string{annPaused: "true"}, cond("Ready", "True", time.Hour)), ""},
	}
	for _, c := range cases {
		if got := codes(classify(c.u, now, 15*time.Minute)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestRecoverySteps(t *testing.T) {
	wedged := []problem{{Code: "create-failed"}, {Code: "deleting"}}

	steps := recoverySteps(wedged, "nopresources.nop.crossplane.io/demo", "my-name", nil, now)
	var kinds []string
	for _, s := range steps {
		kinds = append(kinds, s.Kind)
	}
	if got := strings.Join(kinds, ","); got != "check,check,apply,check,last-resort" {
		t.Fatalf("step kinds = %s", got)
	}
	if want := `{"metadata":{"annotations":{"crossplane-doctor/unwedged-at":"2026-01-01T12:00:00Z","crossplane.io/external-create-failed":null,"crossplane.io/external-create-pending":null,"crossplane.io/external-name":"my-name"}}}`; steps[2].Patch != want {
		t.Errorf("annotate patch = %s", steps[2].Patch)
	}
	if !strings.Contains(steps[2].Cmd, "crossplane.io/external-name=my-name crossplane.io/external-create-failed- crossplane.io/external-create-pending- crossplane-doctor/unwedged-at=2026-01-01T12:00:00Z") {
		t.Errorf("annotate cmd = %s", steps[2].Cmd)
	}

	steps = recoverySteps([]problem{{Code: "deleting"}, {Code: "paused"}}, "x/demo", "demo", nil, now)
	if len(steps) != 3 || steps[1].Kind != "apply" || !strings.Contains(steps[1].Cmd, "crossplane.io/paused-") || steps[2].Kind != "last-resort" {
		t.Errorf("paused steps = %+v", steps)
	}

	// ID-format kind without a known ID: never guess a bare name.
	app := mr(nil)
	app.SetAPIVersion("web.azure.upbound.io/v1beta1")
	app.SetKind("LinuxFunctionApp")
	rec, _ := lookupRecord(app.GetAPIVersion(), app.GetKind())
	if n := externalName(app, "", rec); n != "" {
		t.Fatalf("externalName for ID kind = %q, want empty", n)
	}
	steps = recoverySteps(wedged, "x/demo", "", rec, now)
	hasInput := false
	for _, s := range steps {
		if s.Kind == "apply" {
			t.Errorf("ID kind must have no automatic step without a value, got %+v", s)
		}
		hasInput = hasInput || (s.Kind == "input" && s.Patch == "" && strings.Contains(s.Cmd, "--external-name"))
	}
	if !hasInput {
		t.Errorf("ID kind needs a [you, then xdoc] step with the --external-name command: %+v", steps)
	}
	if n := externalName(app, "/subscriptions/0/x", rec); n != "/subscriptions/0/x" {
		t.Errorf("override ignored: %q", n)
	}

	named := mr(nil)
	_ = unstructured.SetNestedField(named.Object, "real-name", "spec", "forProvider", "name")
	if n := externalName(named, "", nil); n != "real-name" {
		t.Errorf("externalName = %q, want spec.forProvider.name", n)
	}
}

func TestDryRunLine(t *testing.T) {
	cases := []struct {
		f    fixer
		want string
	}{
		{fixer{sawApply: true, sawLast: true}, "add --remove-finalizers"},
		{fixer{sawApply: true}, "--apply performs the [xdoc does] steps."},
		{fixer{sawLast: true}, "needs --apply --remove-finalizers"},
		{fixer{}, "every step is for you"},
	}
	for _, c := range cases {
		got := c.f.dryRunLine()
		if !strings.Contains(got, c.want) {
			t.Errorf("%+v: %q lacks %q", c.f, got, c.want)
		}
		if !c.f.sawLast && strings.Contains(got, "--remove-finalizers") {
			t.Errorf("%+v: mentions --remove-finalizers without a finalizer step: %q", c.f, got)
		}
	}
}

func TestFirstSentenceAndNextCmd(t *testing.T) {
	if got := firstSentence("Find it. Then do more."); got != "Find it" {
		t.Errorf("firstSentence = %q", got)
	}
	if got := nextCmd("a/b", true); !strings.Contains(got, "--external-name '<the ID>' --apply") {
		t.Errorf("nextCmd needsID = %q", got)
	}
	if got := nextCmd("a/b", false); strings.Contains(got, "--external-name") || !strings.HasSuffix(got, "--apply") {
		t.Errorf("nextCmd = %q", got)
	}
}

func TestPostSlackErrorHidesURL(t *testing.T) {
	err := postSlack("http://127.0.0.1:1/secret-token-path", "x")
	if err == nil || strings.Contains(err.Error(), "secret-token-path") {
		t.Errorf("error must exist and not contain the URL: %v", err)
	}
}

func TestScanProgressQuietWhenFast(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "p")
	if err != nil {
		t.Fatal(err)
	}
	var done atomic.Int64
	stop := scanProgress(f, &done, 10)
	stop()
	if fi, _ := f.Stat(); fi.Size() != 0 {
		t.Errorf("a fast scan must print no progress, wrote %d bytes", fi.Size())
	}
}

func TestAzureHint(t *testing.T) {
	top := "/subscriptions/{subscriptionId}/resourceGroups/{resource_group_name}/providers/Microsoft.Network/virtualNetworks/{name}"
	for _, c := range []struct {
		name string
		rec  record
		want string
	}{
		{"subnet", record{TerraformType: "azurerm_subnet", CloudType: "Microsoft.Network/virtualNetworks/subnets", IDTemplate: top + "/subnets/{name}"}, "az network vnet subnet show -g <rg> --vnet-name <vnet> -n <name> --query id -o tsv"},
		{"role assignment", record{TerraformType: "azurerm_role_assignment"}, `az role assignment list --all --query "[?principalId=='<principal-id>' && roleDefinitionName=='<role>'].id" -o tsv`},
		{"lock", record{TerraformType: "azurerm_management_lock"}, `az lock list --resource-group <rg> --query "[?name=='<name>'].id" -o tsv`},
		{"resource group", record{TerraformType: "azurerm_resource_group"}, "az group show -n <name> --query id -o tsv"},
		{"function app", record{TerraformType: "azurerm_linux_function_app"}, "az functionapp show -n <name> -g <rg> --query id -o tsv"},
		{"web app", record{TerraformType: "azurerm_windows_web_app"}, "az webapp show -n <name> -g <rg> --query id -o tsv"},
		{"identity", record{TerraformType: "azurerm_user_assigned_identity"}, "az identity show -g <rg> -n <name> --query id -o tsv"},
		{"top-level typed", record{TerraformType: "azurerm_virtual_network", CloudType: "Microsoft.Network/virtualNetworks", IDTemplate: top}, "az resource list --resource-type Microsoft.Network/virtualNetworks --name <name> --query '[].id' -o tsv"},
		{"child typed, no specific hint", record{TerraformType: "azurerm_other_child", CloudType: "Microsoft.Network/virtualNetworks/other", IDTemplate: top + "/other/{name}"}, "az resource list --name <name> --query '[].id' -o tsv"},
		{"untyped", record{TerraformType: "azurerm_unknown"}, "az resource list --name <name> --query '[].id' -o tsv"},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.rec.Provider = "provider-upjet-azure"
			hs := lookupHints(&c.rec)
			if len(hs) != 1 || hs[0].Cmd != c.want {
				t.Fatalf("got %+v, want cmd %q", hs, c.want)
			}
		})
	}
}

func TestCreateFailedNameTaken(t *testing.T) {
	cases := []struct {
		name, msg string
		taken     bool
	}{
		{"azure storage account", "create failed: 409 Conflict ... StorageAccountAlreadyTaken: The storage account named teststorage is already taken.", true},
		{"s3 bucket taken", "BucketAlreadyExists: The requested bucket name is not available.", true},
		{"s3 bucket yours", "BucketAlreadyOwnedByYou: Your previous request to create the named bucket succeeded and you already own it.", false},
		{"unrelated", "403 Forbidden: client does not have authorization", false},
	}
	for _, c := range cases {
		synced := cond("Synced", "False", time.Minute)
		synced["message"] = c.msg
		u := mr(map[string]string{annFailed: ts(time.Minute)}, cond("Ready", "False", time.Minute), synced)
		probs := classify(u, now, 15*time.Minute)
		var cf problem
		for _, p := range probs {
			if p.Code == "create-failed" {
				cf = p
			}
		}
		if cf.NameTaken != c.taken {
			t.Errorf("%s: NameTaken = %v, want %v", c.name, cf.NameTaken, c.taken)
		}
		if got := strings.Contains(cf.Detail, "another owner or subscription"); got != c.taken {
			t.Errorf("%s: cause text taken-style = %v, want %v: %s", c.name, got, c.taken, cf.Detail)
		}
		if !c.taken && !strings.Contains(cf.Detail, "If the error says the resource already exists") {
			t.Errorf("%s: old cause text lost: %s", c.name, cf.Detail)
		}
		steps := recoverySteps(probs, "x/demo", "demo", nil, now)
		if got := strings.Contains(steps[0].Title, "another owner"); got != c.taken {
			t.Errorf("%s: first step taken-style = %v: %s", c.name, got, steps[0].Title)
		}
	}
}

func TestNormalizeAzureID(t *testing.T) {
	const ok = "/subscriptions/0000/resourceGroups/rg-a/providers/Microsoft.ManagedIdentity/userAssignedIdentities/id-a"
	cases := []struct{ name, in, want, notes string }{
		{"already correct", ok, ok, ""},
		{"lower case", "/subscriptions/0000/resourcegroups/rg-a/providers/Microsoft.ManagedIdentity/userAssignedIdentities/id-a", ok, "'resourcegroups' to 'resourceGroups'"},
		{"upper case", "/SUBSCRIPTIONS/0000/RESOURCEGROUPS/rg-a/PROVIDERS/Microsoft.ManagedIdentity/userAssignedIdentities/id-a", ok, "'SUBSCRIPTIONS' to 'subscriptions', 'RESOURCEGROUPS' to 'resourceGroups', 'PROVIDERS' to 'providers'"},
		{"name holds the keyword", "/subscriptions/0000/resourceGroups/resourcegroups/providers/Microsoft.Network/virtualNetworks/resourcegroups", "/subscriptions/0000/resourceGroups/resourcegroups/providers/Microsoft.Network/virtualNetworks/resourcegroups", ""},
		{"name holds the keyword, lower segment", "/subscriptions/0000/resourcegroups/providers/providers/Microsoft.Network/virtualNetworks/providers", "/subscriptions/0000/resourceGroups/providers/providers/Microsoft.Network/virtualNetworks/providers", "'resourcegroups' to 'resourceGroups'"},
		{"subscription scope", "/subscriptions/0000/PROVIDERS/Microsoft.Authorization/roleAssignments/x", "/subscriptions/0000/providers/Microsoft.Authorization/roleAssignments/x", "'PROVIDERS' to 'providers'"},
		{"non-Azure", "arn:aws:ec2:eu-west-1:1:subnet/resourcegroups", "arn:aws:ec2:eu-west-1:1:subnet/resourcegroups", ""},
		{"bare name", "my-resourcegroups", "my-resourcegroups", ""},
		{"not subscriptions", "/other/0000/resourcegroups/rg", "/other/0000/resourcegroups/rg", ""},
		{"empty", "", "", ""},
	}
	for _, c := range cases {
		got, changes := normalizeAzureID(c.in)
		if got != c.want || strings.Join(changes, ", ") != c.notes {
			t.Errorf("%s: got %q %q, want %q %q", c.name, got, changes, c.want, c.notes)
		}
	}
}

func TestSetNameStep(t *testing.T) {
	const id = "/subscriptions/0/resourceGroups/rg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/x"
	healthy := mr(map[string]string{annExtName: "old"}, cond("Ready", "True", time.Hour), cond("Synced", "True", time.Hour))
	notReady := mr(map[string]string{annExtName: "old"}, cond("Ready", "False", time.Hour), cond("Synced", "True", time.Hour))
	notSynced := mr(map[string]string{annExtName: "old"}, cond("Ready", "True", time.Hour), cond("Synced", "False", time.Hour))
	same := mr(map[string]string{annExtName: id}, cond("Ready", "False", time.Hour))
	cases := []struct {
		name string
		u    *unstructured.Unstructured
		ext  string
		want bool
	}{
		{"ready and synced", healthy, id, false},
		{"not ready", notReady, id, true},
		{"not synced", notSynced, id, true},
		{"same value", same, id, false},
		{"no value given", notReady, "", false},
		{"no annotation yet", mr(nil, cond("Ready", "False", time.Hour)), id, true},
	}
	for _, c := range cases {
		s, ok := setNameStep(c.u, "x/demo", c.ext, now)
		if ok != c.want {
			t.Errorf("%s: ok = %v, want %v", c.name, ok, c.want)
		}
		if ok && (s.Kind != "apply" || s.Title != "Set external-name to the given value and trigger a reconcile." ||
			!strings.Contains(s.Patch, `"crossplane.io/external-name":"`+id+`"`) ||
			!strings.Contains(s.Patch, annNudge) || strings.Contains(s.Patch, "null")) {
			t.Errorf("%s: step = %+v", c.name, s)
		}
	}
}

func linuxFunctionApp(extName string, readyAgo time.Duration, readyStatus string) *unstructured.Unstructured {
	stamp := ts(40 * time.Minute)
	ann := map[string]string{annPending: stamp, annSucceeded: stamp}
	if extName != "" {
		ann[annExtName] = extName
	}
	u := mr(ann, cond("Ready", readyStatus, readyAgo), cond("Synced", "True", readyAgo))
	u.SetAPIVersion("web.azure.upbound.io/v1beta1")
	u.SetKind("LinuxFunctionApp")
	return u
}

func TestNameNotRecorded(t *testing.T) {
	cases := []struct {
		name string
		u    *unstructured.Unstructured
		want string
	}{
		{"live wedge", linuxFunctionApp("", 30*time.Minute, "False"), "name-not-recorded,not-ready"},
		{"too young", linuxFunctionApp("", 5*time.Minute, "False"), ""},
		{"name recorded", linuxFunctionApp("/subscriptions/0/x", 30*time.Minute, "False"), "not-ready"},
		{"ready", linuxFunctionApp("", 30*time.Minute, "True"), ""},
	}
	for _, c := range cases {
		if got := codes(classify(c.u, now, 15*time.Minute)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}

	u := linuxFunctionApp("", 30*time.Minute, "False")
	probs := classify(u, now, 15*time.Minute)
	if !strings.Contains(probs[0].Detail, "the provider reported the create as done but never recorded the external-name") {
		t.Errorf("cause = %q", probs[0].Detail)
	}
	rec, _ := lookupRecord(u.GetAPIVersion(), u.GetKind())
	kinds := func(steps []step) string {
		var k []string
		for _, s := range steps {
			k = append(k, s.Kind)
		}
		return strings.Join(k, ",")
	}

	// Provider-generated ID: look it up, then give it to xdoc, then restart the provider.
	steps := recoverySteps(probs, "x/demo", "", rec, now)
	if got := kinds(steps); got != "check,check,input,check" {
		t.Fatalf("steps = %s", got)
	}
	if !strings.Contains(steps[1].Cmd, "az functionapp show") || !strings.Contains(steps[2].Cmd, "--external-name") ||
		!strings.Contains(steps[3].Title, "restart the provider pod; the provider keeps state that annotations do not clear.") {
		t.Errorf("steps = %+v", steps)
	}

	// With the ID: sets the name, drops pending only, nudges.
	const id = "/subscriptions/0/resourceGroups/rg/providers/Microsoft.Web/sites/app"
	steps = recoverySteps(probs, "x/demo", id, rec, now)
	want := `{"metadata":{"annotations":{"crossplane-doctor/unwedged-at":"2026-01-01T12:00:00Z","crossplane.io/external-create-pending":null,"crossplane.io/external-name":"` + id + `"}}}`
	if got := kinds(steps); got != "check,check,apply,check" || steps[2].Patch != want {
		t.Errorf("steps = %s, patch %s", got, steps[2].Patch)
	}

	// Derivable name (kind without a dataset record): xdoc does it without input.
	steps = recoverySteps(probs, "x/demo", "demo", nil, now)
	if got := kinds(steps); got != "check,apply,check" {
		t.Errorf("derivable steps = %s", got)
	}
}
