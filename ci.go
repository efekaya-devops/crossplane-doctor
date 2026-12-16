package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// fingerprint identifies a finding without its line number, so it survives edits above it.
func fingerprint(f lintFinding) string { return fingerprintIn(f, ".") }

// fingerprintIn identifies a finding by its path relative to dir, so the same
// file matches whether it was passed as a relative or an absolute path, and from
// any working directory.
func fingerprintIn(f lintFinding, dir string) string {
	rule := "problem"
	if f.Prob != nil && f.Prob.Rule != "" {
		rule = f.Prob.Rule
	}
	if f.Maybe {
		rule = "template-maybe"
	}
	file := f.File
	if abs, err := realAbs(file); err == nil {
		if base, err := realAbs(dir); err == nil {
			if rel, err := filepath.Rel(base, abs); err == nil {
				file = filepath.ToSlash(rel)
			}
		}
	}
	key := strings.Join([]string{rule, file, f.Comp, f.Step, f.Res, f.Kind}, "|")
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

type baselineFile struct {
	Findings []baselineEntry `json:"findings"`
}

type baselineEntry struct {
	ID   string `json:"id"`
	Rule string `json:"rule"`
	File string `json:"file"`
	Note string `json:"note"` // for people reading the file
}

func ruleOf(f lintFinding) string {
	if f.Maybe {
		return "template-maybe"
	}
	if f.Prob != nil && f.Prob.Rule != "" {
		return f.Prob.Rule
	}
	return "problem"
}

// writeBaseline records the current problems (not possible problems) in file.
func writeBaseline(file string, findings []lintFinding) (int, error) {
	var b baselineFile
	for _, f := range findings {
		if f.Maybe {
			continue
		}
		b.Findings = append(b.Findings, baselineEntry{fingerprintIn(f, filepath.Dir(file)), ruleOf(f), f.File, f.place() + " (" + f.Kind + ")"})
	}
	slices.SortFunc(b.Findings, func(x, y baselineEntry) int { return strings.Compare(x.File+x.ID, y.File+y.ID) })
	out, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return 0, err
	}
	return len(b.Findings), os.WriteFile(file, append(out, '\n'), 0o644)
}

// applyBaseline drops the findings recorded in the baseline file.
func applyBaseline(file string, findings []lintFinding) (kept []lintFinding, known int, err error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, 0, err
	}
	var b baselineFile
	if err := json.Unmarshal(data, &b); err != nil {
		return nil, 0, fmt.Errorf("%s: %w", file, err)
	}
	have := map[string]bool{}
	for _, e := range b.Findings {
		have[e.ID] = true
	}
	for _, f := range findings {
		if !f.Maybe && have[fingerprintIn(f, filepath.Dir(file))] {
			known++
			continue
		}
		kept = append(kept, f)
	}
	return kept, known, nil
}

// escapeGH escapes a message for a GitHub Actions workflow command.
func escapeGH(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}

func escapeGHProp(s string) string {
	return strings.NewReplacer(",", "%2C", ":", "%3A").Replace(escapeGH(s))
}

// printGitHub writes one workflow command per finding: they show up as
// annotations on the pull request.
func printGitHub(w io.Writer, findings []lintFinding) {
	for _, f := range findings {
		level, msg := "error", ""
		if f.Maybe {
			level, msg = "warning", f.Msg
		} else if f.Prob != nil {
			msg = f.Prob.What + "; why: " + f.Prob.Why + "; fix: " + f.Prob.Fix
		} else {
			msg = f.Msg
		}
		props := "file=" + escapeGHProp(f.File)
		if f.Line > 0 {
			props += fmt.Sprintf(",line=%d", f.Line)
		}
		props += ",title=" + escapeGHProp("xdoc "+ruleOf(f))
		fmt.Fprintf(w, "::%s %s::%s\n", level, props, escapeGH(f.place()+" ("+f.Kind+"): "+msg))
	}
}

// printSARIF writes a SARIF 2.1.0 report that GitHub code scanning reads.
func printSARIF(w io.Writer, findings []lintFinding) error {
	type obj = map[string]interface{}
	rules := []obj{}
	seen := map[string]bool{}
	results := []obj{}
	for _, f := range findings {
		id := ruleOf(f)
		if !seen[id] {
			seen[id] = true
			help := "Check this by hand: the template is not analysed."
			if h, ok := ruleHelp[id]; ok {
				help = "Why: " + h[0] + ". Fix: " + h[1]
			}
			rules = append(rules, obj{"id": id, "shortDescription": obj{"text": id}, "help": obj{"text": help}})
		}
		level, msg := "error", f.Msg
		if f.Maybe {
			level = "warning"
		} else if f.Prob != nil {
			msg = f.Prob.What + " (why: " + f.Prob.Why + ")"
		}
		region := obj{}
		if f.Line > 0 {
			region = obj{"startLine": f.Line}
		}
		results = append(results, obj{
			"ruleId": id, "level": level,
			"message":             obj{"text": f.place() + " (" + f.Kind + "): " + msg},
			"locations":           []obj{{"physicalLocation": obj{"artifactLocation": obj{"uri": f.File}, "region": region}}},
			"partialFingerprints": obj{"xdoc/v1": fingerprint(f)},
		})
	}
	doc := obj{
		"$schema": "https://json.schemastore.org/sarif-2.1.0.json",
		"version": "2.1.0",
		"runs": []obj{{
			"tool":    obj{"driver": obj{"name": "crossplane-doctor", "version": version, "informationUri": "https://github.com/efekaya-devops/crossplane-doctor", "rules": rules}},
			"results": results,
		}},
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(doc)
}

// realAbs is the absolute path with symlinks resolved (/var -> /private/var on
// macOS), so two spellings of one file compare equal.
func realAbs(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r, nil
	}
	return abs, nil
}
