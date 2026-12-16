package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	annExtName   = "crossplane.io/external-name"
	annPending   = "crossplane.io/external-create-pending"
	annSucceeded = "crossplane.io/external-create-succeeded"
	annFailed    = "crossplane.io/external-create-failed"
	annNudge     = "crossplane-doctor/unwedged-at"
	annPaused    = "crossplane.io/paused"
)

type problem struct {
	Code, Detail string
	NameTaken    bool // create-failed because another owner holds the name
}

type condition struct {
	Status, Reason, Message string
	Since                   time.Time
}

func getCondition(u *unstructured.Unstructured, typ string) (condition, bool) {
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		m, _ := c.(map[string]interface{})
		if m["type"] != typ {
			continue
		}
		var out condition
		out.Status, _ = m["status"].(string)
		out.Reason, _ = m["reason"].(string)
		out.Message, _ = m["message"].(string)
		ts, _ := m["lastTransitionTime"].(string)
		out.Since, _ = time.Parse(time.RFC3339, ts)
		return out, true
	}
	return condition{}, false
}

func annTime(ann map[string]string, key string) (time.Time, bool) {
	v, ok := ann[key]
	if !ok {
		return time.Time{}, false
	}
	t, _ := time.Parse(time.RFC3339, v)
	return t, true
}

func age(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func condText(c condition) string {
	switch {
	case c.Reason == "" && c.Message == "":
		return "(no reason given)"
	case c.Message == "":
		return c.Reason
	}
	return c.Reason + ": " + c.Message
}

// nameTakenPatterns match cloud errors that mean another owner holds a
// globally unique name (lowercase). Retrying cannot fix these. Deliberately
// not listed: Azure NameNotAvailable/AlreadyExists (can be your own resource)
// and S3 BucketAlreadyOwnedByYou (yours).
var nameTakenPatterns = []string{
	"storageaccountalreadytaken", // Azure 409: name belongs to another subscription
	"already taken",              // Azure storage account message text
	"bucketalreadyexists",        // S3: bucket namespace is shared across accounts
}

func nameTaken(msgs ...string) bool {
	for _, m := range msgs {
		m = strings.ToLower(m)
		for _, p := range nameTakenPatterns {
			if strings.Contains(m, p) {
				return true
			}
		}
	}
	return false
}

// classify returns why a managed resource is stuck, or nothing when it looks fine.
func classify(u *unstructured.Unstructured, now time.Time, olderThan time.Duration) []problem {
	var out []problem
	ann := u.GetAnnotations()
	ready, hasReady := getCondition(u, "Ready")
	synced, hasSynced := getCondition(u, "Synced")
	failed, hasFailed := annTime(ann, annFailed)
	succeeded, hasSucceeded := annTime(ann, annSucceeded)
	pending, hasPending := annTime(ann, annPending)
	succeededAfter := func(t time.Time) bool { return hasSucceeded && !succeeded.Before(t) }

	// No age check: every failed retry rewrites the timestamp. A Ready resource
	// keeps a stale annotation forever, so that is not a wedge.
	if hasFailed && !succeededAfter(failed) && ready.Status != "True" {
		detail := fmt.Sprintf("the last external create failed (%s) and none succeeded after it. If the error says the resource already exists, it was created but its external-name was never recorded.", ann[annFailed])
		taken := nameTaken(synced.Message, ready.Message)
		if taken {
			detail = fmt.Sprintf("the last external create failed (%s) and none succeeded after it. The error says the name is already taken, so it is probably held by another owner or subscription. Removing the create lock will not make the create succeed: check with the lookup hint below whether the resource is yours, and rename the resource if it is not.", ann[annFailed])
		}
		out = append(out, problem{Code: "create-failed", Detail: detail, NameTaken: taken})
	}
	if hasPending && !succeededAfter(pending) && !(hasFailed && !failed.Before(pending)) && now.Sub(pending) > olderThan {
		out = append(out, problem{Code: "create-pending", Detail: fmt.Sprintf(
			"a create started at %s never recorded a result. Crossplane will not reconcile or delete this resource until the pending annotation is removed.", ann[annPending])})
	}
	// The create succeeded but the provider never wrote the name back.
	if hasSucceeded && ann[annExtName] == "" && hasReady && ready.Status == "False" && now.Sub(ready.Since) > olderThan {
		out = append(out, problem{Code: "name-not-recorded", Detail: fmt.Sprintf(
			"the provider reported the create as done but never recorded the external-name (external-create-succeeded: %s). The cloud resource probably exists.", ann[annSucceeded])})
	}
	if hasReady && ready.Status == "False" && now.Sub(ready.Since) > olderThan {
		out = append(out, problem{Code: "not-ready", Detail: fmt.Sprintf("Ready=False for %s: %s", age(now.Sub(ready.Since)), condText(ready))})
	}
	if hasSynced && synced.Status == "False" && now.Sub(synced.Since) > olderThan {
		out = append(out, problem{Code: "not-synced", Detail: fmt.Sprintf("Synced=False for %s: %s", age(now.Sub(synced.Since)), condText(synced))})
	}
	if !hasReady && !hasSynced && now.Sub(u.GetCreationTimestamp().Time) > olderThan {
		out = append(out, problem{Code: "no-status", Detail: fmt.Sprintf("no conditions after %s, so no provider has reconciled it", age(now.Sub(u.GetCreationTimestamp().Time)))})
	}
	if dt := u.GetDeletionTimestamp(); dt != nil && now.Sub(dt.Time) > olderThan {
		out = append(out, problem{Code: "deleting", Detail: fmt.Sprintf("deletion requested %s ago, still held by finalizers %v", age(now.Sub(dt.Time)), u.GetFinalizers())})
		if ann[annPaused] == "true" {
			out = append(out, problem{Code: "paused", Detail: "reconciliation is paused (crossplane.io/paused=true), so the provider will not delete it"})
		}
	}
	return out
}

type step struct {
	Kind  string // check (you do it), apply (--apply does it), last-resort (needs --remove-finalizers too)
	Title string
	Cmd   string
	Patch string // JSON merge patch sent by --apply
	More  bool   // only shown with -v
}

func has(probs []problem, codes ...string) bool {
	for _, p := range probs {
		for _, c := range codes {
			if p.Code == c {
				return true
			}
		}
	}
	return false
}

// externalName picks the name to point Crossplane at: an explicit override,
// then the current annotation, then the spec field the kind's external-name
// stands for (from the identity dataset, default name), then metadata.name.
// For provider-generated kinds only an override or the current annotation
// counts; guessing a bare name there is what breaks them.
func externalName(u *unstructured.Unstructured, override string, rec *record) string {
	if override != "" {
		return override
	}
	if cur := u.GetAnnotations()[annExtName]; cur != "" {
		return cur
	}
	field := "name"
	if rec != nil {
		if rec.Identity == "provider-generated" || rec.BaseClass == "provider-generated" {
			return "" // the cloud assigns the ID; the caller turns "" into a check step
		}
		if rec.Pinnable && rec.ExternalNameIs != "" && rec.ExternalNameIs != "cloud-generated ID" {
			field = rec.ExternalNameIs
		}
	}
	// The provider fills the field the external-name stands for from
	// metadata.name when the spec leaves it out, so fall back to that.
	if n, _, _ := unstructured.NestedString(u.Object, "spec", "forProvider", camel(field)); n != "" {
		return n
	}
	return u.GetName()
}

// camel turns a Terraform field name (fargate_profile_name) into the
// camelCase JSON name the provider's CRD uses (fargateProfileName).
func camel(s string) string {
	parts := strings.Split(s, "_")
	for i := 1; i < len(parts); i++ {
		if parts[i] != "" {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9._/:=@%+-]+$`)

func shq(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// annotateStep sets external-name, removes the given create-* annotations and
// adds the nudge. Without a name it asks for one instead.
func annotateStep(target, extName string, rec *record, now time.Time, locks ...string) step {
	// Providers ignore changes to the external-create-* annotations, so
	// removing the lock alone does not trigger a reconcile. The extra
	// annotation does.
	stamp := now.UTC().Format(time.RFC3339)
	anns := map[string]interface{}{annExtName: extName, annNudge: stamp}
	cmd := fmt.Sprintf("kubectl annotate %s %s", target, shq(annExtName+"="+extName))
	for _, l := range locks {
		anns[l] = nil
		cmd += " " + l + "-"
	}
	patch, _ := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{"annotations": anns}})
	annotate := step{
		Kind:  "apply",
		Title: "Point Crossplane at the existing resource, remove the create lock and trigger a reconcile.",
		Cmd:   fmt.Sprintf("%s %s=%s --overwrite", cmd, annNudge, stamp),
		Patch: string(patch),
	}
	if extName == "" {
		annotate.Kind = "input"
		annotate.Title = "Give " + progName() + " the ID you found and it does this step: it sets the external-name, removes the create lock and triggers a reconcile. Run the command below with the real ID."
		if rec != nil {
			annotate.Title += fmt.Sprintf(" (This kind is %s", rec.Identity)
			if rec.WedgeReason != "" {
				annotate.Title += "; " + rec.WedgeReason
			}
			annotate.Title += ".)"
		}
		placeholder := "<the external-name>"
		if rec != nil && rec.Identity == "provider-generated" {
			placeholder = "<the full ID>"
		}
		annotate.Cmd = fmt.Sprintf("%s fix %s --external-name '%s' --apply", progName(), target, placeholder)
		annotate.Patch = ""
	}
	return annotate
}

// recoverySteps lists what to do for the problems found. target is the kubectl
// resource argument, including "-n <ns>" for namespaced resources.
func recoverySteps(probs []problem, target, extName string, rec *record, now time.Time) []step {
	var steps []step
	wedged := has(probs, "create-failed", "create-pending")
	taken := false
	for _, p := range probs {
		taken = taken || p.NameTaken
	}
	if wedged {
		first := step{Kind: "check", Title: "Find the cloud resource in the provider's console or CLI. If it exists, external-name must be its name (or ID). If it does not exist, removing the lock lets the provider carry on: create it again, or finish a pending delete."}
		if taken {
			first.Title = "The name is probably held by another owner or subscription. Use the lookup below to check whether the resource is yours. If it is not, rename the resource: removing the create lock only makes the provider retry and fail the same way."
		}
		steps = append(steps, first,
			step{Kind: "check", More: true, Title: "If a composition or GitOps tool sets external-name on this object, make sure it sets the same value, or it will undo the next step."},
		)
		steps = append(steps, lookupHints(rec)...)
		annotate := annotateStep(target, extName, rec, now, annFailed, annPending)
		if taken {
			annotate.Title = "Only if the resource is yours: point Crossplane at it, remove the create lock and trigger a reconcile."
		}
		steps = append(steps, annotate, step{Kind: "check", More: true,
			Title: "Watch it reconcile. If nothing changes within a few minutes, restart the provider pod.",
			Cmd:   "kubectl get " + target + " -w"})
	}
	nnr := has(probs, "name-not-recorded")
	if !wedged && nnr {
		steps = append(steps, step{Kind: "check", Title: "The create succeeded, so the cloud resource should exist. Find it in the provider's console or CLI: external-name must be its name (or ID)."})
		steps = append(steps, lookupHints(rec)...)
		steps = append(steps, annotateStep(target, extName, rec, now, annPending), step{Kind: "check",
			Title: "If nothing changes within a few minutes, restart the provider pod; the provider keeps state that annotations do not clear."})
	}
	if !wedged && !nnr && has(probs, "not-ready", "not-synced", "no-status", "deleting") {
		title := "Read the condition message and the events. Common causes: a missing or wrong ProviderConfig or credentials, a value the cloud API rejects, a dependency that is not ready, or (when deleting) something in the cloud that still depends on this resource."
		if has(probs, "no-status") {
			title = "No provider has touched this resource. Check that the provider for this kind is installed and healthy (kubectl get providers) and that the ProviderConfig it references exists."
		}
		steps = append(steps, step{Kind: "check", Title: title, Cmd: "kubectl describe " + target})
	}
	if has(probs, "paused") {
		steps = append(steps, step{
			Kind:  "apply",
			Title: "Unpause it so the provider can delete the cloud resource and remove the finalizer itself.",
			Cmd:   fmt.Sprintf("kubectl annotate %s %s-", target, annPaused),
			Patch: fmt.Sprintf(`{"metadata":{"annotations":{%q:null}}}`, annPaused),
		})
	}
	if has(probs, "deleting") {
		steps = append(steps, step{
			Kind:  "last-resort",
			Title: "Only after you have confirmed the cloud resource is gone: remove the finalizers so Kubernetes can drop the object. If the cloud resource still exists it becomes orphaned: nothing manages or deletes it any more and it keeps costing money.",
			Cmd:   fmt.Sprintf(`kubectl patch %s --type=merge -p '{"metadata":{"finalizers":[]}}'`, target),
			Patch: `{"metadata":{"finalizers":null}}`,
		})
	}
	return steps
}

// lookupHints lists concrete ways to find the cloud resource for this kind.
// They are printed only, never run.
func lookupHints(rec *record) []step {
	if rec == nil {
		return nil
	}
	switch {
	case rec.TerraformType == "aws_subnet":
		return []step{{Kind: "check",
			Title: "Look the subnet up in the AWS CLI:",
			Cmd:   "aws ec2 describe-subnets --region <region> --filters Name=vpc-id,Values=<vpc-id> Name=cidr-block,Values=<cidr> --query 'Subnets[].SubnetId' --output text"}}
	case rec.Provider == "provider-upjet-azure":
		title, cmd := azureHint(rec)
		return []step{{Kind: "check", Title: title, Cmd: cmd}}
	case rec.TerraformType == "aws_network_acl_rule":
		return []step{{Kind: "check",
			Title: "Compute the rule's cloud ID offline:",
			Cmd:   progName() + " hashid nacl-rule --nacl <acl-id> --rule <number> --egress=<true|false> --protocol <protocol as written in the MR>"}}
	}
	return nil
}

// azureHints are verified `az` lookups for kinds that `az resource list` cannot find.
var azureHints = map[string][2]string{
	"azurerm_subnet":                 {"Look the subnet up in Azure:", "az network vnet subnet show -g <rg> --vnet-name <vnet> -n <name> --query id -o tsv"},
	"azurerm_role_assignment":        {"Look the role assignment up in Azure:", `az role assignment list --all --query "[?principalId=='<principal-id>' && roleDefinitionName=='<role>'].id" -o tsv`},
	"azurerm_management_lock":        {"Look the lock up in Azure:", `az lock list --resource-group <rg> --query "[?name=='<name>'].id" -o tsv`},
	"azurerm_resource_group":         {"Look the resource group up in Azure:", "az group show -n <name> --query id -o tsv"},
	"azurerm_linux_function_app":     {"Look the function app up in Azure:", "az functionapp show -n <name> -g <rg> --query id -o tsv"},
	"azurerm_windows_function_app":   {"Look the function app up in Azure:", "az functionapp show -n <name> -g <rg> --query id -o tsv"},
	"azurerm_linux_web_app":          {"Look the web app up in Azure:", "az webapp show -n <name> -g <rg> --query id -o tsv"},
	"azurerm_windows_web_app":        {"Look the web app up in Azure:", "az webapp show -n <name> -g <rg> --query id -o tsv"},
	"azurerm_user_assigned_identity": {"Look the identity up in Azure (the ID comes back with a lower-case resourcegroups segment; xdoc fixes the case):", "az identity show -g <rg> -n <name> --query id -o tsv"},
}

// azureHint picks the lookup for an Azure kind: a per-kind command, else
// `az resource list` narrowed by type for top-level kinds, else the generic one.
func azureHint(rec *record) (title, cmd string) {
	if h, ok := azureHints[rec.TerraformType]; ok {
		return h[0], h[1]
	}
	title = "Look the resource up in Azure:"
	// Only top-level types (ns/type); child types are invisible to `az resource list`.
	if strings.Count(rec.CloudType, "/") == 1 && strings.HasPrefix(rec.IDTemplate, "/subscriptions/") && strings.Count(rec.IDTemplate, "/providers/") == 1 {
		return title, "az resource list --resource-type " + rec.CloudType + " --name <name> --query '[].id' -o tsv"
	}
	return title, "az resource list --name <name> --query '[].id' -o tsv"
}

// stepLabel says who does a step: the user by hand, or xdoc when --apply is given.
func stepLabel(kind string, long bool) string {
	switch kind {
	case "apply":
		return "xdoc does"
	case "input":
		return "you, then xdoc"
	case "last-resort":
		if long {
			return "xdoc does, only with --remove-finalizers"
		}
		return "xdoc (flag)"
	}
	return "you do"
}

const stepLegend = "Steps marked [you do] are advice: nothing runs them, and some need a value only you can find. Steps marked [xdoc does] are carried out by this command when you add --apply. Steps marked [you, then xdoc] need a value from you first (an ID); run the command shown once you have it."

// normalizeAzureID fixes the case of the keyword segments (subscriptions,
// resourceGroups, providers) at their standard positions. `az` returns
// resourcegroups, which the provider's ID parser rejects. Names are never
// touched. It returns the changes as "'old' to 'new'".
func normalizeAzureID(id string) (string, []string) {
	p := strings.Split(id, "/")
	if len(p) < 4 || p[0] != "" || !strings.EqualFold(p[1], "subscriptions") {
		return id, nil
	}
	var changes []string
	fix := func(i int, want string) bool {
		if i >= len(p) || !strings.EqualFold(p[i], want) {
			return false
		}
		if p[i] != want {
			changes = append(changes, fmt.Sprintf("'%s' to '%s'", p[i], want))
			p[i] = want
		}
		return true
	}
	fix(1, "subscriptions")
	if fix(3, "resourceGroups") {
		fix(5, "providers")
	} else {
		fix(3, "providers")
	}
	return strings.Join(p, "/"), changes
}

// setNameStep is the step for an explicit --external-name when the resource is
// not healthy and the annotation differs: it corrects a wrong name after the
// create locks are gone. Never for a resource that is Ready and Synced.
func setNameStep(u *unstructured.Unstructured, target, extName string, now time.Time) (step, bool) {
	if extName == "" || u.GetAnnotations()[annExtName] == extName {
		return step{}, false
	}
	ready, _ := getCondition(u, "Ready")
	synced, _ := getCondition(u, "Synced")
	if ready.Status != "False" && synced.Status != "False" {
		return step{}, false
	}
	s := annotateStep(target, extName, nil, now)
	s.Title = "Set external-name to the given value and trigger a reconcile."
	return s, true
}
