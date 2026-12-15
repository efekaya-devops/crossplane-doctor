package main

import "testing"

func TestNaclRuleID(t *testing.T) {
	// Verified against the Terraform AWS provider's hash.
	if got := naclRuleID("acl-0fe2a88c9076d3be6", 100, false, "-1"); got != "nacl-989123708" {
		t.Errorf("got %q, want nacl-989123708", got)
	}
}
