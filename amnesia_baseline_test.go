package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func baseReport() amnesiaReport {
	return amnesiaReport{
		Total: 3, Returns: 1,
		Resources: []fate{
			{Composition: "a", Example: "x/ex1.yaml", Resource: "r1", Kind: "Subnet", Verdict: vReturns},
			{Composition: "a", Example: "x/ex1.yaml", Resource: "r2", Kind: "Subnet", Verdict: vRenamed, Why: "w"},
			{Composition: "b", Example: "x/ex2.yaml", Resource: "r3", Kind: "Vault", Verdict: vLost, Why: "w"},
		},
		NotChecked:   []string{"c with x/ex3.yaml: boom"},
		notCheckedOf: map[string]notChecked{"c with x/ex3.yaml: boom": {"c", "c.yaml"}},
	}
}

func TestAmnesiaBaseline(t *testing.T) {
	file := filepath.Join(t.TempDir(), "b.json")
	rep := baseReport()
	if n, err := writeAmnesiaBaseline(file, rep); err != nil || n != 3 {
		t.Fatalf("what is not \"returns\" is recorded: n=%d err=%v", n, err)
	}
	kept, known, gone, err := applyAmnesiaBaseline(file, rep)
	if err != nil || known != 3 || gone != 0 || !kept.ok() {
		t.Errorf("same answers: known=%d gone=%d ok=%v err=%v", known, gone, kept.ok(), err)
	}

	// Path of the example, other text of the failure: still the same answers.
	moved := baseReport()
	moved.Resources[1].Example = "elsewhere/ex9.yaml"
	moved.NotChecked = []string{"c with y/ex4.yaml: other message"}
	moved.notCheckedOf = map[string]notChecked{moved.NotChecked[0]: {"c", "c.yaml"}}
	if kept, _, _, _ := applyAmnesiaBaseline(file, moved); !kept.ok() {
		t.Error("the example's path and the error text are not part of the identity")
	}

	worse := baseReport()
	worse.Resources[1].Verdict = vLost
	if kept, _, gone, _ := applyAmnesiaBaseline(file, worse); kept.ok() || len(kept.Resources) != 2 || gone != 1 {
		t.Errorf("a changed verdict is new, and the old answer is gone: %+v gone=%d", kept.Resources, gone)
	}

	added := baseReport()
	added.NotChecked = append(added.NotChecked, "d: no example found")
	added.notCheckedOf["d: no example found"] = notChecked{"d", "d.yaml"}
	if kept, _, _, _ := applyAmnesiaBaseline(file, added); kept.ok() || len(kept.NotChecked) != 1 {
		t.Error("a Composition that is not checked now is new")
	}

	fixed := baseReport()
	fixed.Resources[1].Verdict = vReturns
	if kept, known, gone, _ := applyAmnesiaBaseline(file, fixed); !kept.ok() || known != 2 || gone != 1 {
		t.Errorf("a recorded answer that is gone exits 0 and is counted: known=%d gone=%d", known, gone)
	}
}

func TestAmnesiaGitHub(t *testing.T) {
	var b bytes.Buffer
	printAmnesiaGitHub(&b, baseReport())
	out := b.String()
	if strings.Count(out, "::error ") != 3 || !strings.Contains(out, "title=xdoc amnesia-renamed") || !strings.Contains(out, "file=x%2Fex1.yaml") && !strings.Contains(out, "file=x/ex1.yaml") || strings.Contains(out, "r1") {
		t.Errorf("one annotation per answer that is not \"comes back\":\n%s", out)
	}
}
