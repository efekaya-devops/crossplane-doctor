package main

import (
	"regexp"
	"testing"
)

func TestKnownFailures(t *testing.T) {
	seen := map[string]bool{}
	for _, f := range knownFailures() {
		if seen[f.Slug] || !regexp.MustCompile(`^[a-z0-9-]+$`).MatchString(f.Slug) {
			t.Errorf("slug %q is used twice or is no URL part", f.Slug)
		}
		seen[f.Slug] = true
		if f.Title == "" || f.Cause == "" || f.Fix == "" || f.Avoid == "" || f.Seen == "" {
			t.Errorf("%s has an empty field", f.Slug)
		}
		found := false
		for _, m := range matchFailures(f.Message) {
			found = found || m.Slug == f.Slug
		}
		if !found {
			t.Errorf("%s does not match its own message", f.Slug)
		}
	}
	if m := matchFailures("/subscriptions/x/resourceGroups/y/providers/Microsoft.Web/serverFarms/z is Ready"); len(m) != 0 {
		t.Errorf("a correct ID matches %s", m[0].Slug)
	}
}
