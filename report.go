package main

import (
	"errors"
	"fmt"
	"io"
	"os"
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

// printLintReport writes the findings grouped by file, then a summary.
// It returns the number of problems (possible problems are not counted).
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
	group := func(list []lintFinding) (order []string, by map[string][]lintFinding) {
		by = map[string][]lintFinding{}
		for _, f := range list {
			if _, ok := by[f.File]; !ok {
				order = append(order, f.File)
			}
			by[f.File] = append(by[f.File], f)
		}
		return
	}

	order, by := group(problems)
	for _, file := range order {
		fmt.Fprintln(w, st.bold(file))
		for _, f := range by[file] {
			loc := f.place()
			if loc == "" {
				loc = f.Kind
			} else {
				loc += " (" + f.Kind + ")"
			}
			fmt.Fprintln(w, "  "+st.red("✗")+" "+loc)
			p := f.Prob
			if p == nil {
				p = &pinProblem{What: f.Msg}
			}
			fmt.Fprintln(w, wrap(p.What, "      ", "      ", width))
			if p.Why != "" {
				fmt.Fprintln(w, wrap(p.Why, "      "+st.dim("why")+" ", "          ", width))
			}
			if p.Fix != "" {
				fmt.Fprintln(w, wrap(p.Fix, "      "+st.green("fix")+" ", "          ", width))
			}
			fmt.Fprintln(w)
		}
	}

	if len(maybes) > 0 {
		fmt.Fprintln(w, st.yellow("Possible problems")+" (templates are not analysed, so check these by hand)")
		order, by := group(maybes)
		for _, file := range order {
			fmt.Fprintln(w, "  "+st.bold(file))
			for _, f := range by[file] {
				fmt.Fprintln(w, wrap(f.place()+": "+f.Msg, "    "+st.yellow("?")+" ", "      ", width))
			}
		}
		fmt.Fprintln(w)
	}

	switch {
	case len(problems) > 0:
		fmt.Fprintf(w, "%s %d problem(s) in %d file(s); %d composed resource(s) checked.\n", st.red("✗"), len(problems), len(order), checked)
	case checked == 0:
		fmt.Fprintln(w, "Nothing was checked: found no composed resources of the providers in the identity dataset.")
	default:
		fmt.Fprintf(w, "%s %d composed resource(s) checked, no external-name problems found.\n", st.green("✓"), checked)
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
			fmt.Fprintln(w, wrap("Not checked: "+strings.Join(parts, ", ")+". These Compositions could not be rendered (see above), so what their functions create is not covered.", "", "  ", width))
		} else {
			fmt.Fprintln(w, wrap("Not checked: "+strings.Join(parts, ", ")+". These functions build resources from code or templates, which lint does not read, so what they create is not covered. Let lint render them for you (needs the crossplane CLI and Docker):", "", "  ", width))
			fmt.Fprintln(w, "  "+progName()+" lint --render")
			fmt.Fprintln(w, wrap("Or lint rendered output yourself:", "", "  ", width))
			fmt.Fprintln(w, "  crossplane render xr.yaml composition.yaml functions.yaml | "+progName()+" lint -")
		}
	}
	return len(problems)
}

func sortStrings(s []string) { slices.Sort(s) }

// printRenderSummary says what happened to each Composition lint tried to render.
func printRenderSummary(w io.Writer, st style, outcomes []renderOutcome) {
	if len(outcomes) == 0 {
		return
	}
	width := termWidth()
	fmt.Fprintln(w)
	fmt.Fprintln(w, st.bold("Rendered with crossplane render"))
	for _, o := range outcomes {
		name := o.Job.Name
		switch {
		case o.Err == nil:
			line := "  " + st.green("✓") + " " + name
			if o.Job.Example != nil {
				line += st.dim("  (example: " + o.Job.Example.File + ")")
			}
			fmt.Fprintln(w, line)
		case errors.Is(o.Err, errNoExample):
			typeKind, _, _ := unstructured.NestedString(o.Job.Comp.Doc, "spec", "compositeTypeRef", "kind")
			fmt.Fprintln(w, wrap(name+": no example found. Add an example "+typeKind+" (or its claim) in the same directory tree.", "  "+st.yellow("–")+" ", "    ", width))
		default:
			fmt.Fprintln(w, wrap(name+": "+o.Err.Error(), "  "+st.red("✗")+" ", "    ", width))
		}
		for _, n := range o.Job.Notes {
			fmt.Fprintln(w, wrap(n, "      "+st.dim("note")+" ", "           ", width))
		}
		if len(o.Job.Missing) > 0 {
			fmt.Fprintln(w, wrap("no Function document found for: "+strings.Join(o.Job.Missing, ", "), "      "+st.dim("note")+" ", "           ", width))
		}
	}
}
