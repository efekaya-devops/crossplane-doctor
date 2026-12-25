package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

// An answer is identified by Composition, composed resource, kind and verdict,
// so a resource that gets worse or changes verdict is new. Not the example, a
// line number or a path: those change without the answer changing.
func fateID(f fate) string {
	return hashKey("amnesia", f.Composition, f.Resource, f.Kind, string(f.Verdict))
}

func notCheckedID(comp string) string { return hashKey("amnesia", comp, "not-checked") }

func hashKey(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:8])
}

// amnesiaEntries lists every answer that is not "returns", by ID.
func amnesiaEntries(rep amnesiaReport) []baselineEntry {
	var out []baselineEntry
	for _, f := range rep.Resources {
		if f.Verdict != vReturns {
			out = append(out, baselineEntry{ID: fateID(f), Rule: "amnesia-" + string(f.Verdict), Note: fmt.Sprintf("%s / %s (%s)", f.Composition, f.Resource, f.Kind)})
		}
	}
	for _, n := range rep.NotChecked {
		c := rep.notCheckedOf[n].Comp
		out = append(out, baselineEntry{ID: notCheckedID(c), Rule: "amnesia-not-checked", Note: c})
	}
	slices.SortFunc(out, func(x, y baselineEntry) int { return strings.Compare(x.Note+x.ID, y.Note+y.ID) })
	return slices.CompactFunc(out, func(x, y baselineEntry) bool { return x.ID == y.ID })
}

func writeAmnesiaBaseline(file string, rep amnesiaReport) (int, error) {
	b := baselineFile{Findings: amnesiaEntries(rep)}
	out, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return 0, err
	}
	return len(b.Findings), os.WriteFile(file, append(out, '\n'), 0o644)
}

// applyAmnesiaBaseline keeps only the answers the baseline does not record.
// gone counts recorded answers that no longer occur.
func applyAmnesiaBaseline(file string, rep amnesiaReport) (kept amnesiaReport, known, gone int, err error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return rep, 0, 0, err
	}
	var b baselineFile
	if err := json.Unmarshal(data, &b); err != nil {
		return rep, 0, 0, fmt.Errorf("%s: %w", file, err)
	}
	have, seen := map[string]bool{}, map[string]bool{}
	for _, e := range b.Findings {
		have[e.ID] = true
	}
	kept = rep
	kept.Resources, kept.NotChecked = []fate{}, []string{}
	for _, f := range rep.Resources {
		switch id := fateID(f); {
		case f.Verdict == vReturns:
			kept.Resources = append(kept.Resources, f)
		case have[id]:
			known, seen[id] = known+1, true
		default:
			kept.Resources = append(kept.Resources, f)
		}
	}
	for _, n := range rep.NotChecked {
		if id := notCheckedID(rep.notCheckedOf[n].Comp); have[id] {
			known, seen[id] = known+1, true
		} else {
			kept.NotChecked = append(kept.NotChecked, n)
		}
	}
	for id := range have {
		if !seen[id] {
			gone++
		}
	}
	return kept, known, gone, nil
}

// printAmnesiaGitHub writes one annotation per answer that is not "returns".
func printAmnesiaGitHub(w io.Writer, rep amnesiaReport) {
	var fs []lintFinding
	for _, f := range rep.Resources {
		if f.Verdict == vReturns {
			continue
		}
		why := f.Why
		if len(f.Fields) > 0 {
			why += ": " + strings.Join(f.Fields, ", ")
		}
		fs = append(fs, lintFinding{File: f.Example, Kind: f.Kind, Comp: f.Composition, Res: f.Resource, Msg: why,
			Prob: &pinProblem{Rule: "amnesia-" + string(f.Verdict), What: "after a rebuild this is " + string(f.Verdict), Why: why, Fix: "run amnesia for the full report"}})
	}
	for _, n := range rep.NotChecked {
		nc := rep.notCheckedOf[n]
		fs = append(fs, lintFinding{File: nc.File, Comp: nc.Comp, Msg: n,
			Prob: &pinProblem{Rule: "amnesia-not-checked", What: n, Why: "the render failed, so nothing is predicted for it", Fix: "make the render work; lint --render shows why"}})
	}
	printGitHub(w, fs)
}
