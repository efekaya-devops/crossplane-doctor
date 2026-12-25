package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// termWidth is where long lines wrap; COLUMNS overrides it.
func termWidth() int {
	if n, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil && n >= 40 {
		return n
	}
	return 100
}

// wrap breaks text into lines of at most width, the first starting with
// first and the rest with rest.
func wrap(text, first, rest string, width int) string {
	var b strings.Builder
	line := first
	empty := true
	for _, w := range strings.Fields(text) {
		if !empty && len(line)+1+len(w) > width {
			b.WriteString(line + "\n")
			line, empty = rest, true
		}
		if !empty {
			line += " "
		}
		line += w
		empty = false
	}
	b.WriteString(line)
	return b.String()
}

// style adds colour when writing to a terminal (and NO_COLOR is not set).
type style struct{ on bool }

func newStyle(f *os.File) style {
	if os.Getenv("NO_COLOR") != "" {
		return style{}
	}
	fi, err := f.Stat()
	return style{err == nil && fi.Mode()&os.ModeCharDevice != 0}
}

func (s style) wrap(code, t string) string {
	if !s.on {
		return t
	}
	return "\x1b[" + code + "m" + t + "\x1b[0m"
}
func (s style) bold(t string) string   { return s.wrap("1", t) }
func (s style) red(t string) string    { return s.wrap("31", t) }
func (s style) yellow(t string) string { return s.wrap("33", t) }
func (s style) green(t string) string  { return s.wrap("32", t) }
func (s style) dim(t string) string    { return s.wrap("2", t) }

// where is the finding's place in the file: composition, step, resource.
func (f lintFinding) place() string {
	var parts []string
	for _, p := range []string{f.Comp, f.Step, f.Res} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, " › ")
}

// nonComposing are functions whose steps create no resources, so skipping them
// loses nothing.
var nonComposing = []string{"environment-configs", "auto-ready", "extra-resources"}

func composes(fn string) bool {
	for _, n := range nonComposing {
		if strings.Contains(fn, n) {
			return false
		}
	}
	return true
}

// ruleHelp explains each rule once, at the end of the report.
var ruleHelp = map[string][2]string{
	"unpinned": {
		"a create that is slow to report back can leave external-name empty; the next reconcile then creates again and the resource wedges with external-create-failed",
		"patch crossplane.io/external-name from the same field that sets the name. `lint --diff` shows the fix, `lint --fix --apply` writes it.",
	},
	"pinned-cloud-id": {
		"the cloud assigns this kind's ID, so a pinned value is never the real one",
		"remove the pin.",
	},
	"name-clash": {
		"two composites of different kinds get the same composed object name or external-name when their claims share a name",
		"make the name depend on the composite kind, or record the sharing in a baseline (xdoc:ignore comments do not reach rendered findings).",
	},
	"id-format": {
		"the pin does not have the format this kind's external-name takes",
		"pin the bare value, or where the full Azure ID is needed build it with CombineFromComposite:",
	},
}

const combineSnippet = `      - type: CombineFromComposite
        combine:
          variables:
            - fromFieldPath: spec.subscriptionId
            - fromFieldPath: spec.resourceGroup
            - fromFieldPath: metadata.name
          strategy: string
          string: { fmt: "/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Web/sites/%s" }
        toFieldPath: metadata.annotations[crossplane.io/external-name]`

// where is the finding's place: file:line.
func (f lintFinding) at() string {
	if f.Line > 0 {
		return fmt.Sprintf("%s:%d", f.File, f.Line)
	}
	return f.File
}

// printLintReport writes one line per finding, a summary, then each rule that
// appeared explained once. It returns the number of problems (possible
// problems are not counted).
func printLintReport(w io.Writer, st style, findings []lintFinding, skipped []string, checked int, rendered bool) int {
	width := termWidth()
	var problems, maybes []lintFinding
	for _, f := range findings {
		if f.Maybe {
			maybes = append(maybes, f)
		} else {
			problems = append(problems, f)
		}
	}
	files := map[string]bool{}
	var rules []string
	for _, f := range problems {
		files[f.File] = true
		r := "problem"
		if f.Prob != nil && f.Prob.Rule != "" {
			r = f.Prob.Rule
		}
		if !slices.Contains(rules, r) {
			rules = append(rules, r)
		}
	}

	for _, f := range problems {
		rule := "problem"
		if f.Prob != nil && f.Prob.Rule != "" {
			rule = f.Prob.Rule
		}
		loc := f.place()
		if loc == "" {
			loc = f.Kind
		} else {
			loc += " (" + f.Kind + ")"
		}
		line := st.bold(f.at()) + "  " + st.red("✗ "+rule) + "  " + loc
		if f.Via != "" {
			line += st.dim("  [via " + f.Via + "]")
		}
		fmt.Fprintln(w, line)
		if f.Prob != nil && rule != "unpinned" {
			fmt.Fprintln(w, wrap(f.Prob.What, "    ", "    ", width))
		}
	}

	if len(maybes) > 0 {
		if len(problems) > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintln(w, st.yellow("Possible problems")+" (templates are not analysed, so check these by hand)")
		for _, f := range maybes {
			fmt.Fprintln(w, wrap(f.place()+": "+f.Msg, "  "+st.bold(f.at())+"  "+st.yellow("?")+" ", "      ", width))
		}
	}

	fmt.Fprintln(w)
	switch {
	case len(problems) > 0:
		fmt.Fprintf(w, "%s %d problem(s) in %d file(s); %d composed resource(s) checked.\n", st.red("✗"), len(problems), len(files), checked)
	case checked == 0:
		fmt.Fprintln(w, "Nothing was checked: found no composed resources of the providers in the identity dataset.")
	default:
		fmt.Fprintf(w, "%s %d composed resource(s) checked, no external-name problems found.\n", st.green("✓"), checked)
	}

	if len(rules) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, st.bold("Rules"))
		for _, r := range rules {
			h, ok := ruleHelp[r]
			if !ok {
				continue
			}
			fmt.Fprintln(w, "  "+st.red(r))
			fmt.Fprintln(w, wrap(h[0], "    "+st.dim("why")+" ", "        ", width))
			fmt.Fprintln(w, wrap(h[1], "    "+st.green("fix")+" ", "        ", width))
			if r == "id-format" {
				fmt.Fprintln(w, st.dim(combineSnippet))
			}
		}
	}

	if len(rules) > 0 {
		fmt.Fprintln(w, wrap("To accept a finding on purpose, put a comment inside the resource: # xdoc:ignore <rule> -- <reason>", "  ", "  ", width))
	}

	count := map[string]int{}
	for _, fn := range skipped {
		if composes(fn) {
			count[fn]++
		}
	}
	if len(count) > 0 {
		var parts []string
		for fn, n := range count {
			parts = append(parts, fmt.Sprintf("%d %s step(s)", n, fn))
		}
		sortStrings(parts)
		fmt.Fprintln(w)
		if rendered {
			fmt.Fprintln(w, wrap("Not checked: "+strings.Join(parts, ", ")+". These Compositions could not be rendered (see below), so what their functions create is not covered.", "", "  ", width))
		} else {
			fmt.Fprintln(w, wrap("Not checked: "+strings.Join(parts, ", ")+". Run with --render to check them (needs the crossplane CLI and Docker):", "", "  ", width))
			fmt.Fprintln(w, "  "+progName()+" lint --render")
		}
	}
	return len(problems)
}

// printRenderSummary says what happened to each Composition lint tried to
// render. Without verbose it lists only what did not render.
func printRenderSummary(w io.Writer, st style, outcomes []renderOutcome, verbose bool) {
	if len(outcomes) == 0 {
		return
	}
	width := termWidth()
	ok, failed, noExample := 0, 0, 0
	for _, o := range outcomes {
		switch {
		case o.Err == nil:
			ok++
		case errors.Is(o.Err, errNoExample):
			noExample++
		default:
			failed++
		}
	}
	line := fmt.Sprintf("%d rendered", ok)
	if failed > 0 {
		line += fmt.Sprintf(", %d failed", failed)
	}
	if noExample > 0 {
		line += fmt.Sprintf(", %d without an example", noExample)
	}
	if !verbose && (ok > 0 || failed+noExample > 0) {
		line += " (--list shows them all)"
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, st.bold("crossplane render")+": "+line)
	for _, o := range outcomes {
		name := o.Job.Name
		switch {
		case o.Err == nil:
			if !verbose {
				continue
			}
			l := "  " + st.green("✓") + " " + name
			if o.Job.Example != nil {
				l += st.dim("  [via " + o.Job.Label + "]")
			}
			fmt.Fprintln(w, l)
		case errors.Is(o.Err, errNoExample):
			typeKind, _, _ := unstructured.NestedString(o.Job.Comp.Doc, "spec", "compositeTypeRef", "kind")
			fmt.Fprintln(w, wrap(name+": no example found. Add an example "+typeKind+" (or its claim) that names it in compositionRef or compositionSelector, or is the only Composition for that kind.", "  "+st.yellow("–")+" ", "    ", width))
		default:
			via := ""
			if o.Job.Label != "" {
				via = " [via " + o.Job.Label + "]"
			}
			head, hint := explainRenderErr(o.Err, o.Job.Notes)
			fmt.Fprintln(w, wrap(name+via+": "+head, "  "+st.red("✗")+" ", "    ", width))
			if hint != "" {
				fmt.Fprintln(w, wrap(hint, "      "+st.dim("what to do")+" ", "                  ", width))
			}
		}
		if verbose || o.Err != nil {
			for _, n := range o.Job.Notes {
				fmt.Fprintln(w, wrap(n, "      "+st.dim("note")+" ", "           ", width))
			}
			if len(o.Job.Missing) > 0 {
				fmt.Fprintln(w, wrap("no Function document found for: "+strings.Join(o.Job.Missing, ", "), "      "+st.dim("note")+" ", "           ", width))
			}
		}
	}
}

var (
	reStep = regexp.MustCompile(`pipeline step "([^"]+)" returned a fatal result`)
	reFail = regexp.MustCompile(`error calling fail: (.+?)(?:\n|$)`)
)

// explainRenderErr turns crossplane's nested render error into one line that
// says where it broke, plus what to do. Unknown errors pass through unchanged.
func explainRenderErr(err error, notes []string) (head, hint string) {
	msg := strings.Join(strings.Fields(err.Error()), " ")
	if m := reFail.FindStringSubmatch(msg); m != nil {
		step := "a template step"
		if sm := reStep.FindStringSubmatch(msg); sm != nil {
			step = "step " + sm[1]
		}
		head = "the Composition's own check in " + step + " stopped the render: " + m[1]
		hint = "This is a guard in the Composition, not an external-name problem. The example does not satisfy it: change the example, not the Composition."
		for _, n := range notes {
			if strings.Contains(n, "names no Composition") {
				hint += " This example names no Composition, so it was also tried against ones it was not written for. Add compositionRef to it to stop that."
				break
			}
		}
		return head, hint
	}
	switch {
	case strings.Contains(msg, "Cannot connect to the Docker daemon"), strings.Contains(msg, "docker.sock"):
		return msg, "Docker is not reachable. Start it, or set DOCKER_HOST (colima: docker context use colima)."
	case strings.Contains(msg, "cannot pull") || strings.Contains(msg, "pull access denied"):
		return msg, "A Function image could not be pulled. Check the network and the package address in the Function document."
	}
	return msg, ""
}

func sortStrings(s []string) { slices.Sort(s) }
