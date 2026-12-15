package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

// cmdExplain prints what the identity dataset knows about one kind.
func cmdExplain(args []string) int {
	fs := flag.NewFlagSet("explain", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	out := fs.String("o", "", "output format: text or json")
	pos, err := parse(fs, args)
	if err != nil || len(pos) != 1 {
		return badUsage("explain", errOr(err, "explain needs exactly one argument: a kind, group/Kind or Terraform type"))
	}
	if *out != "" && *out != "text" && *out != "json" {
		return fail(fmt.Errorf("unknown output format %q (want text or json)", *out))
	}
	matches := matchRecords(pos[0])
	switch len(matches) {
	case 0:
		msg := fmt.Sprintf("no record matches %q", pos[0])
		if near := nearKinds(pos[0]); len(near) > 0 {
			msg += "; similar: " + strings.Join(near, ", ")
		}
		return fail(errors.New(msg))
	case 1:
	default:
		fmt.Printf("%q matches several kinds:\n", pos[0])
		for _, r := range matches {
			ref := kindRefOf(r)
			fmt.Printf("  %s/%s (%s)\n", ref.Group, ref.Kind, r.TerraformType)
		}
		return 1
	}
	r := matches[0]
	if *out == "json" {
		b, err := json.MarshalIndent(r, "", "  ")
		if err != nil {
			return fail(err)
		}
		fmt.Println(string(b))
		return 0
	}
	printExplain(r)
	return 0
}

// matchRecords finds records by kind or terraform type, case-insensitively;
// a group/Kind argument also matches the group.
func matchRecords(arg string) []*record {
	group, kind, hasGroup := strings.Cut(arg, "/")
	if !hasGroup {
		kind = arg
	}
	var out []*record
	for _, r := range allRecords() {
		ref := kindRefOf(r)
		if hasGroup && ref.Group != group {
			continue
		}
		if !strings.EqualFold(ref.Kind, kind) && !strings.EqualFold(r.TerraformType, kind) {
			continue
		}
		out = append(out, r)
	}
	return out
}

func printExplain(r *record) {
	ref := kindRefOf(r)
	var groups []string
	if r.Cluster.Group != "" {
		groups = append(groups, r.Cluster.Group)
	}
	if r.Namespaced.Group != "" && r.Namespaced.Group != r.Cluster.Group {
		groups = append(groups, r.Namespaced.Group)
	}
	fmt.Printf("%s (%s) = %s, %s %s\n", ref.Kind, strings.Join(groups, ", "), r.TerraformType, r.Provider, r.ProviderVersion)
	fmt.Printf("identity:        %s\n", r.Identity)
	fmt.Printf("external-name:   %s\n", r.ExternalNameIs)
	tmpl := r.IDTemplate
	if tmpl == "" {
		tmpl = "(none)"
	}
	fmt.Printf("ID template:     %s\n", tmpl)
	pin := "no"
	if r.Pinnable {
		pin = "yes"
	}
	fmt.Printf("pinnable:        %s\n", pin)
	risk := r.WedgeRisk
	if risk == "" {
		risk = "(unknown)"
	}
	fmt.Printf("wedge risk:      %s\n", risk)
	if len(r.KnownIssues) == 0 {
		fmt.Printf("known issues:    (none)\n")
	} else {
		for _, ki := range r.KnownIssues {
			fmt.Printf("known issues:    %s (%s)\n", ki.URL, ki.State)
		}
	}
	fmt.Printf("upstream rule:   %s\n", upstreamRule(r))
	fmt.Println()
	switch {
	case r.Identity == "provider-generated" && r.Provider == "provider-upjet-azure":
		fmt.Println("Pin only the full ARM ID (/subscriptions/...), never a bare name. If the provider loses the ID, find it in Azure and set it (see `" + progName() + " fix`).")
	case r.Identity == "provider-generated":
		fmt.Println("Do not pin. If the provider loses the ID, find it in the cloud and set it (see `" + progName() + " fix`).")
	case r.Pinnable:
		fmt.Println("Pin it in the composition from the same field that sets the name.")
	default:
		fmt.Println("Check the upstream rule before pinning.")
	}
}

var simpleArg = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// upstreamRule renders the upstream function with its simple args quoted and
// anything else (templates, IDs) replaced by "...".
func upstreamRule(r *record) string {
	if r.UpstreamFunc == "" {
		return "(unknown)"
	}
	if len(r.UpstreamArgs) == 0 {
		return r.UpstreamFunc
	}
	args := make([]string, 0, len(r.UpstreamArgs))
	for _, a := range r.UpstreamArgs {
		if simpleArg.MatchString(a) {
			args = append(args, `"`+a+`"`)
		} else {
			args = append(args, "...")
		}
	}
	return r.UpstreamFunc + "(" + strings.Join(args, ", ") + ")"
}

// nearKinds lists up to five kinds or Terraform types that contain arg, for
// the "no record matches" message.
func nearKinds(arg string) []string {
	_, kind, ok := strings.Cut(arg, "/")
	if !ok {
		kind = arg
	}
	kind = strings.ToLower(kind)
	var out []string
	for _, r := range allRecords() {
		ref := kindRefOf(r)
		if strings.Contains(strings.ToLower(ref.Kind), kind) || strings.Contains(r.TerraformType, kind) {
			out = append(out, ref.Group+"/"+ref.Kind)
		}
	}
	slices.Sort(out)
	if len(out) > 5 {
		out = out[:5]
	}
	return out
}
