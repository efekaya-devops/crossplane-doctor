// Command crossplane-doctor finds and explains stuck Crossplane managed resources.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

var version = "dev"

const usage = `crossplane-doctor finds and explains stuck Crossplane managed resources.

Usage:
  crossplane-doctor lint [--exceptions FILE] <dir|file|->
  crossplane-doctor scan [--older-than 15m] [--slack-webhook URL] [--context NAME]
  crossplane-doctor fix <kind>/<name> [-n NAMESPACE] [--apply] [--remove-finalizers]
                        [--external-name NAME] [--context NAME]
  crossplane-doctor explain <Kind|group/Kind|terraform_type> [-o json]
  crossplane-doctor hashid nacl-rule --nacl ID --rule N --egress=true|false --protocol P
  crossplane-doctor version

lint   checks Composition YAML (or rendered managed resources) for external-name problems.
scan   lists stuck managed resources in the current cluster. Read-only.
fix    prints the recovery steps for one resource. --apply performs the
       Kubernetes-side ones (annotations; finalizers only with --remove-finalizers).
       It never calls a cloud API.
explain prints what the identity dataset knows about a kind: how its
       external-name is derived, whether pinning helps, and known upstream issues.
hashid computes a cloud ID the Terraform provider derives by hashing
       (nacl-rule: the network ACL rule ID).

The --exceptions file overrides the identity dataset for the kinds it lists,
for providers the dataset does not cover.

Exit codes: 0 nothing found, 1 findings, 2 error.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var code int
	switch args := os.Args[2:]; os.Args[1] {
	case "lint":
		code = cmdLint(args)
	case "scan":
		code = cmdScan(args)
	case "fix":
		code = cmdFix(args)
	case "explain":
		code = cmdExplain(args)
	case "hashid":
		code = cmdHashid(args)
	case "version", "--version":
		fmt.Println(version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		code = 2
	}
	os.Exit(code)
}

// parse allows flags after positional arguments, which flag.Parse does not.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func fail(err error) int {
	fmt.Fprintln(os.Stderr, "error:", err)
	return 2
}

func cmdLint(args []string) int {
	fs := flag.NewFlagSet("lint", flag.ContinueOnError)
	exPath := fs.String("exceptions", "", "override the identity dataset for the kinds it lists (optional)")
	pos, err := parse(fs, args)
	if err != nil || len(pos) != 1 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	ex, err := loadExceptions(*exPath)
	if err != nil {
		return fail(err)
	}
	findings, skipped, err := lintPath(pos[0], ex)
	if len(skipped) > 0 {
		count := map[string]int{}
		for _, fn := range skipped {
			count[fn]++
		}
		var parts []string
		for fn, n := range count {
			parts = append(parts, fmt.Sprintf("%s (%d)", fn, n))
		}
		slices.Sort(parts)
		fmt.Fprintln(os.Stderr, "note: pipeline steps using other functions were not checked:", strings.Join(parts, ", "))
	}
	for _, f := range findings {
		fmt.Println(f)
	}
	if err != nil {
		return fail(err)
	}
	if len(findings) > 0 {
		fmt.Printf("\n%d external-name problem(s) found\n", len(findings))
		return 1
	}
	fmt.Println("ok: no external-name problems found")
	return 0
}

type mrType struct {
	gvr            schema.GroupVersionResource
	kind, singular string
	namespaced     bool
}

func (t mrType) target(u *unstructured.Unstructured) string {
	s := t.gvr.Resource + "." + t.gvr.Group + "/" + u.GetName()
	if t.namespaced {
		s += " -n " + u.GetNamespace()
	}
	return s
}

func kube(kctx string) (dynamic.Interface, string, error) {
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: kctx}).ClientConfig()
	if err != nil {
		return nil, "", err
	}
	cfg.QPS, cfg.Burst = 50, 100 // providers install hundreds of CRDs
	dc, err := dynamic.NewForConfig(cfg)
	return dc, cfg.Host, err
}

// managedTypes returns every CRD in the "managed" category, the same set
// `kubectl get managed` lists.
func managedTypes(ctx context.Context, dc dynamic.Interface) ([]mrType, error) {
	crds, err := dc.Resource(schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}).
		List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var out []mrType
	for _, crd := range crds.Items {
		cats, _, _ := unstructured.NestedStringSlice(crd.Object, "spec", "names", "categories")
		if !slices.Contains(cats, "managed") {
			continue
		}
		t := mrType{}
		t.gvr.Group, _, _ = unstructured.NestedString(crd.Object, "spec", "group")
		t.gvr.Resource, _, _ = unstructured.NestedString(crd.Object, "spec", "names", "plural")
		t.kind, _, _ = unstructured.NestedString(crd.Object, "spec", "names", "kind")
		t.singular, _, _ = unstructured.NestedString(crd.Object, "spec", "names", "singular")
		scope, _, _ := unstructured.NestedString(crd.Object, "spec", "scope")
		t.namespaced = scope == "Namespaced"
		versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
		for _, v := range versions {
			vm, _ := v.(map[string]interface{})
			if vm["storage"] == true {
				t.gvr.Version, _ = vm["name"].(string)
			}
		}
		out = append(out, t)
	}
	return out, nil
}

func cmdScan(args []string) int {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	olderThan := fs.Duration("older-than", 15*time.Minute, "only report problems older than this")
	webhook := fs.String("slack-webhook", os.Getenv("SLACK_WEBHOOK_URL"), "post a summary to this Slack incoming webhook (default $SLACK_WEBHOOK_URL)")
	kctx := fs.String("context", "", "kubeconfig context (default: current)")
	if pos, err := parse(fs, args); err != nil || len(pos) != 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	dc, _, err := kube(*kctx)
	if err != nil {
		return fail(err)
	}
	ctx := context.Background()
	mrTypes, err := managedTypes(ctx, dc)
	if err != nil {
		return fail(err)
	}

	now := time.Now()
	var summary []string
	for _, t := range mrTypes {
		list, err := dc.Resource(t.gvr).Namespace("").List(ctx, metav1.ListOptions{})
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: list %s: %v\n", t.gvr, err)
			continue
		}
		for i := range list.Items {
			u := &list.Items[i]
			probs := classify(u, now, *olderThan)
			if len(probs) == 0 {
				continue
			}
			target := t.target(u)
			rec, _ := lookupRecord(u.GetAPIVersion(), u.GetKind())
			fmt.Println(target)
			codes := make([]string, len(probs))
			for i, p := range probs {
				fmt.Printf("  %-15s %s\n", p.Code, p.Detail)
				codes[i] = p.Code
			}
			fmt.Println("  recovery (run `crossplane-doctor fix " + target + "` for the commands):")
			for _, s := range recoverySteps(probs, target, externalName(u, "", rec), rec, now) {
				first, _, _ := strings.Cut(s.Title, ". ")
				fmt.Printf("    %-12s %s\n", s.Kind, strings.TrimSuffix(first, "."))
			}
			fmt.Println()
			summary = append(summary, fmt.Sprintf("`%s`: %s", target, strings.Join(codes, ", ")))
		}
	}
	fmt.Printf("%d managed resource type(s) checked, %d stuck resource(s) found\n", len(mrTypes), len(summary))
	if len(summary) == 0 {
		return 0
	}
	if *webhook != "" {
		text := fmt.Sprintf("*crossplane-doctor: %d stuck managed resource(s)*\n• %s", len(summary), strings.Join(summary, "\n• "))
		if err := postSlack(*webhook, text); err != nil {
			fmt.Fprintln(os.Stderr, "warning: slack post failed:", err)
		}
	}
	return 1
}

func postSlack(url, text string) error {
	body, _ := json.Marshal(map[string]string{"text": text})
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return errors.New(resp.Status)
	}
	return nil
}

func resolveType(mrTypes []mrType, arg string) (mrType, error) {
	arg = strings.ToLower(arg)
	var hits []mrType
	for _, t := range mrTypes {
		for _, n := range []string{strings.ToLower(t.kind), t.gvr.Resource, t.singular} {
			if arg == n || arg == n+"."+t.gvr.Group {
				hits = append(hits, t)
				break
			}
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return mrType{}, fmt.Errorf("no managed resource type matches %q", arg)
	}
	var names []string
	for _, h := range hits {
		names = append(names, h.gvr.Resource+"."+h.gvr.Group)
	}
	return mrType{}, fmt.Errorf("%q is ambiguous, use one of: %s", arg, strings.Join(names, ", "))
}

func cmdFix(args []string) int {
	fs := flag.NewFlagSet("fix", flag.ContinueOnError)
	ns := fs.String("n", "", "namespace (namespaced managed resources only)")
	apply := fs.Bool("apply", false, "perform the apply steps (default: dry run)")
	rmFinalizers := fs.Bool("remove-finalizers", false, "with --apply, also perform the last-resort finalizer removal")
	extName := fs.String("external-name", "", "the cloud resource's real name or ID (default: derived from the object)")
	kctx := fs.String("context", "", "kubeconfig context (default: current)")
	pos, err := parse(fs, args)
	if err != nil || len(pos) != 1 || !strings.Contains(pos[0], "/") {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	typeArg, name, _ := strings.Cut(pos[0], "/")
	dc, host, err := kube(*kctx)
	if err != nil {
		return fail(err)
	}
	ctx := context.Background()
	mrTypes, err := managedTypes(ctx, dc)
	if err != nil {
		return fail(err)
	}
	t, err := resolveType(mrTypes, typeArg)
	if err != nil {
		return fail(err)
	}
	if t.namespaced && *ns == "" {
		return fail(fmt.Errorf("%s is namespaced: pass -n", t.kind))
	}
	if !t.namespaced {
		*ns = ""
	}
	client := dc.Resource(t.gvr).Namespace(*ns)
	u, err := client.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fail(err)
	}

	target := t.target(u)
	now := time.Now()
	probs := classify(u, now, 0)
	fmt.Printf("%s (cluster %s)\n", target, host)
	if len(probs) == 0 {
		fmt.Println("  nothing stuck found")
		return 0
	}
	for _, p := range probs {
		fmt.Printf("  %-15s %s\n", p.Code, p.Detail)
	}
	rec, _ := lookupRecord(u.GetAPIVersion(), u.GetKind())
	steps := recoverySteps(probs, target, externalName(u, *extName, rec), rec, now)
	fmt.Println("\nSteps:")
	for i, s := range steps {
		fmt.Printf("%d. [%s] %s\n", i+1, s.Kind, s.Title)
		if s.Cmd != "" {
			fmt.Printf("     %s\n", s.Cmd)
		}
	}
	if rec != nil && len(rec.KnownIssues) > 0 {
		fmt.Println("\nKnown upstream issues:")
		for _, ki := range rec.KnownIssues {
			fmt.Printf("  %s (%s)\n", ki.URL, ki.State)
		}
	}
	if !*apply {
		fmt.Println("\nDry run: nothing changed. --apply performs the [apply] steps; add --remove-finalizers for the [last-resort] one.")
		return 0
	}

	fmt.Println()
	unwedged := false
	for _, s := range steps {
		if s.Patch == "" {
			continue
		}
		if s.Kind == "last-resort" {
			if !*rmFinalizers {
				fmt.Println("skipped (needs --remove-finalizers):", s.Cmd)
				continue
			}
			if unwedged {
				fmt.Println("skipped: the provider can act again now; give it a few minutes to delete the resource itself, then re-run if it is still stuck")
				continue
			}
		}
		if _, err := client.Patch(ctx, name, types.MergePatchType, []byte(s.Patch), metav1.PatchOptions{}); err != nil {
			return fail(err)
		}
		fmt.Println("done:", s.Cmd)
		unwedged = unwedged || s.Kind == "apply"
	}
	return 0
}
