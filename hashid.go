package main

import (
	"flag"
	"fmt"
	"hash/crc32"
	"io"
	"strconv"
)

// cmdHashid computes cloud IDs the Terraform provider derives by hashing.
func cmdHashid(args []string) int {
	if len(args) == 0 || args[0] != "nacl-rule" {
		return badUsage("hashid", "hashid needs a subcommand; the only one is nacl-rule")
	}
	fs := flag.NewFlagSet("hashid nacl-rule", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	nacl := fs.String("nacl", "", "the network ACL's ID (acl-...)")
	rule := fs.Int("rule", 0, "the rule number")
	egress := fs.Bool("egress", false, "true for an egress rule, false for ingress")
	protocol := fs.String("protocol", "", "the protocol exactly as configured (e.g. -1, tcp, 6)")
	pos, err := parse(fs, args[1:])
	switch {
	case err != nil:
		return badUsage("hashid", err.Error())
	case len(pos) != 0 && (pos[0] == "true" || pos[0] == "false"):
		return badUsage("hashid", "write --egress="+pos[0]+" with an equals sign (a space makes it a separate argument)")
	case len(pos) != 0:
		return badUsage("hashid", "unexpected argument "+pos[0])
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	for _, name := range []string{"nacl", "rule", "egress", "protocol"} {
		if !set[name] {
			return badUsage("hashid", "--"+name+" is required; a missing value would silently give a different ID")
		}
	}
	if *nacl == "" || *protocol == "" {
		return badUsage("hashid", "--nacl and --protocol must not be empty")
	}
	fmt.Println(naclRuleID(*nacl, *rule, *egress, *protocol))
	return 0
}

// naclRuleID mirrors the Terraform AWS provider's network_acl_rule ID hash.
func naclRuleID(naclID string, ruleNumber int, egress bool, protocol string) string {
	sum := crc32.ChecksumIEEE([]byte(fmt.Sprintf("%s-%d-%t-%s-", naclID, ruleNumber, egress, protocol)))
	return "nacl-" + strconv.Itoa(int(sum))
}
