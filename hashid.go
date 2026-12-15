package main

import (
	"flag"
	"fmt"
	"hash/crc32"
	"os"
	"strconv"
)

// cmdHashid computes cloud IDs the Terraform provider derives by hashing.
func cmdHashid(args []string) int {
	if len(args) == 0 || args[0] != "nacl-rule" {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	fs := flag.NewFlagSet("hashid nacl-rule", flag.ContinueOnError)
	nacl := fs.String("nacl", "", "the network ACL's ID (acl-...)")
	rule := fs.Int("rule", 0, "the rule number")
	egress := fs.Bool("egress", false, "true for an egress rule, false for ingress")
	protocol := fs.String("protocol", "", "the protocol exactly as configured (e.g. -1, tcp, 6)")
	pos, err := parse(fs, args[1:])
	if err != nil || len(pos) != 0 || *nacl == "" || *protocol == "" {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	fmt.Println(naclRuleID(*nacl, *rule, *egress, *protocol))
	return 0
}

// naclRuleID mirrors the Terraform AWS provider's network_acl_rule ID hash.
func naclRuleID(naclID string, ruleNumber int, egress bool, protocol string) string {
	sum := crc32.ChecksumIEEE([]byte(fmt.Sprintf("%s-%d-%t-%s-", naclID, ruleNumber, egress, protocol)))
	return "nacl-" + strconv.Itoa(int(sum))
}
