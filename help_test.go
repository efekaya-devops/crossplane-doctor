package main

import (
	"os"
	"strings"
	"testing"
)

func TestProgName(t *testing.T) {
	old := os.Args[0]
	defer func() { os.Args[0] = old }()
	for arg, want := range map[string]string{
		"/home/x/.krew/bin/kubectl-crossplane_doctor": "kubectl crossplane-doctor",
		"crossplane-doctor":                           "crossplane-doctor",
		"/usr/local/bin/xdoc":                         "xdoc",
	} {
		os.Args[0] = arg
		if got := progName(); got != want {
			t.Errorf("%s: got %q, want %q", arg, got, want)
		}
	}
}

func TestUsageTipOnlyAsPlugin(t *testing.T) {
	old := os.Args[0]
	defer func() { os.Args[0] = old }()
	os.Args[0] = "kubectl-crossplane_doctor"
	if u := usageText(); !strings.Contains(u, "kubectl xdoc scan") || !strings.Contains(u, "kubectl crossplane-doctor <command>") {
		t.Errorf("plugin usage lacks alias tip or plugin name:\n%s", u)
	}
	os.Args[0] = "crossplane-doctor"
	if u := usageText(); strings.Contains(u, "alias") {
		t.Errorf("standalone usage should not show the kubectl alias tip:\n%s", u)
	}
}

func TestEveryCommandHasHelpWithExample(t *testing.T) {
	for _, cmd := range []string{"scan", "fix", "lint", "amnesia", "import", "upgrade", "explain", "known", "mcp", "hashid"} {
		h, ok := helpFor(cmd)
		if !ok {
			t.Errorf("no help for %s", cmd)
			continue
		}
		if !strings.Contains(h, "Example") || strings.Contains(h, "{p}") {
			t.Errorf("%s help lacks an example or has an unrendered placeholder", cmd)
		}
		if !strings.Contains(usageText(), cmd) {
			t.Errorf("%s missing from the overview", cmd)
		}
	}
}

func TestBadUsageShowsOnlyThatCommand(t *testing.T) {
	r, w, _ := os.Pipe()
	old := os.Stderr
	os.Stderr = w
	code := badUsage("lint", "lint needs one argument")
	w.Close()
	os.Stderr = old
	b := make([]byte, 4096)
	n, _ := r.Read(b)
	out := string(b[:n])
	if code != 2 || !strings.Contains(out, "error: lint needs one argument") || !strings.Contains(out, "Usage: ") || strings.Contains(out, "Commands:") {
		t.Errorf("code %d, output:\n%s", code, out)
	}
}

func TestHelpStatesWhatPermissionsAreNeeded(t *testing.T) {
	for _, cmd := range []string{"scan", "fix"} {
		h, _ := helpFor(cmd)
		if h = strings.Join(strings.Fields(h), " "); !strings.Contains(h, "Needs:") || !strings.Contains(h, "platform admin") {
			t.Errorf("%s help does not say what it needs", cmd)
		}
	}
	if !strings.Contains(usageText(), "platform-admin") {
		t.Error("overview does not mention permissions")
	}
}
