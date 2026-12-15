package main

import (
	"fmt"
	"os"
	"regexp"
	"strings"
)

// # xdoc:ignore <rule> -- <reason>, inside a composed resource or in the
// comment lines right above it, accepts that finding on purpose.
var reIgnore = regexp.MustCompile(`(?:^|\s)#\s*xdoc:ignore\s+([a-z-]+)(?:\s+--\s*(\S.*?))?\s*$`)

// applyIgnores drops the findings accepted by an xdoc:ignore comment with a
// reason. A comment without a reason does not count; it is reported in bad.
func applyIgnores(findings []lintFinding) (kept []lintFinding, suppressed int, bad []string) {
	cache := lineCache{}
	text := map[string][]string{}
	for _, f := range findings {
		if f.Prob == nil || f.File == "" || f.Comp == "" || f.Via != "" {
			kept = append(kept, f)
			continue
		}
		lines, ok := text[f.File]
		if !ok {
			if data, err := os.ReadFile(f.File); err == nil {
				lines, _, _ = splitLines(data)
			}
			text[f.File] = lines
		}
		node := cache.locateNode(f)
		if node == nil || len(lines) == 0 {
			kept = append(kept, f)
			continue
		}
		first, last := node.Line, min(lastLine(node), len(lines))
		for first > 1 && strings.HasPrefix(strings.TrimSpace(lines[first-2]), "#") {
			first--
		}
		drop := false
		for ln := first; ln <= last; ln++ {
			m := reIgnore.FindStringSubmatch(lines[ln-1])
			if m == nil || m[1] != f.Prob.Rule {
				continue
			}
			if m[2] == "" {
				bad = append(bad, fmt.Sprintf("%s:%d: xdoc:ignore %s needs a reason: write `# xdoc:ignore %s -- <why>`", f.File, ln, m[1], m[1]))
				continue
			}
			drop = true
		}
		if drop {
			suppressed++
		} else {
			kept = append(kept, f)
		}
	}
	return
}
