package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// fixItem is one "external-name is not pinned" finding and what --fix does about it.
type fixItem struct {
	File, Comp, Step, Res, Kind string
	Line                        int
	Source                      string // where the pin comes from
	Reason                      string // set when the finding cannot be fixed
	// For the check after writing.
	mode     string // "patch" or "literal"
	patchIdx int
	docIdx   int
}

func (it fixItem) fixable() bool { return it.Reason == "" }

func (it fixItem) where() string {
	parts := []string{it.Comp}
	if it.Step != "" {
		parts = append(parts, it.Step)
	}
	parts = append(parts, it.Res)
	return strings.Join(parts, "/")
}

// fixSuggestion is a finding in a step run by another function: not edited.
type fixSuggestion struct {
	File, Comp, Step, Kind string
	Line                   int
}

// fixEdit inserts Lines after the 1-based old line After.
type fixEdit struct {
	After int
	Lines []string
}

// fileFix is the outcome for one file.
type fileFix struct {
	File        string
	Old, New    []byte
	Items       []fixItem
	Suggestions []fixSuggestion
	Edits       []fixEdit
}

func splitLines(data []byte) (lines []string, eol string, final bool) {
	eol = "\n"
	if bytes.Contains(data, []byte("\r\n")) {
		eol = "\r\n"
	}
	s := string(data)
	final = strings.HasSuffix(s, "\n")
	s = strings.TrimSuffix(s, "\n")
	if s == "" && !final {
		return nil, eol, false
	}
	lines = strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	return lines, eol, final
}

func joinLines(lines []string, eol string, final bool) []byte {
	s := strings.Join(lines, eol)
	if final {
		s += eol
	}
	return []byte(s)
}

func yamlDocsBytes(data []byte) []*yaml.Node {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var out []*yaml.Node
	for {
		var n yaml.Node
		if err := dec.Decode(&n); err != nil {
			return out
		}
		if n.Kind == yaml.DocumentNode && len(n.Content) == 1 {
			out = append(out, n.Content[0])
		} else {
			out = append(out, &yaml.Node{}) // keep indexes aligned with documents
		}
	}
}

// mapEntry returns the key and value nodes of key in a mapping.
func mapEntry(m *yaml.Node, key string) (k, v *yaml.Node) {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i], m.Content[i+1]
		}
	}
	return nil, nil
}

// lastLine is the last line a node covers.
func lastLine(n *yaml.Node) int {
	end := n.Line
	if n.Kind == yaml.ScalarNode && (n.Style&yaml.LiteralStyle != 0 || n.Style&yaml.FoldedStyle != 0) {
		end = n.Line + strings.Count(strings.TrimRight(n.Value, "\n"), "\n") + 1
	} else if n.Kind == yaml.ScalarNode {
		end = n.Line + strings.Count(n.Value, "\n")
	}
	for _, c := range n.Content {
		if l := lastLine(c); l > end {
			end = l
		}
	}
	return end
}

var writesComposed = map[string]bool{"": true, "FromCompositeFieldPath": true, "FromEnvironmentFieldPath": true, "CombineFromComposite": true, "CombineFromEnvironment": true}

// patchSource describes what a name patch reads from.
func patchSource(p *yaml.Node) string {
	typ := scalar(mapGet(p, "type"))
	if typ == "" {
		typ = "FromCompositeFieldPath"
	}
	if strings.HasPrefix(typ, "Combine") {
		return typ + " patch to metadata.name"
	}
	return fmt.Sprintf("%s patch from %s", typ, scalar(mapGet(p, "fromFieldPath")))
}

// planFile works out the fixes for the unpinned findings of one file.
func planFileFix(file string, data []byte, findings []lintFinding) fileFix {
	res := fileFix{File: file, Old: data, New: data}
	lines, eol, final := splitLines(data)
	docs := yamlDocsBytes(data)

	for _, f := range findings {
		if f.File != file {
			continue
		}
		if f.Maybe {
			res.Suggestions = append(res.Suggestions, fixSuggestion{file, f.Comp, f.Step, f.Kind, f.Line})
			continue
		}
		if f.Prob == nil || f.Prob.Rule != "unpinned" || f.Via != "" || f.Res == "" {
			continue
		}
		it := fixItem{File: file, Comp: f.Comp, Step: f.Step, Res: f.Res, Kind: f.Kind, Line: f.Line}
		var resNode *yaml.Node
		var setsNode *yaml.Node
		for di, d := range docs {
			if scalar(mapPath(d, "metadata", "name")) != f.Comp || scalar(mapGet(d, "kind")) != "Composition" {
				continue
			}
			rs, _ := compositionResources(d)
			for _, r := range rs {
				if scalar(mapGet(r.Node, "name")) == f.Res && (f.Step == "" || r.Step == f.Step) {
					resNode, it.docIdx = r.Node, di
					setsNode = patchSetsOf(d, r.Step)
				}
			}
		}
		if resNode == nil {
			it.Reason = "cannot find the resource in the file"
			res.Items = append(res.Items, it)
			continue
		}
		if it.Line == 0 {
			it.Line = resNode.Line
		}
		edit := planResource(&it, resNode, setsNode, lines)
		if edit != nil {
			res.Edits = append(res.Edits, *edit)
		}
		res.Items = append(res.Items, it)
	}

	if len(res.Edits) > 0 {
		out := slices.Clone(lines)
		edits := slices.Clone(res.Edits)
		slices.SortFunc(edits, func(a, b fixEdit) int { return b.After - a.After })
		for _, e := range edits {
			ins := slices.Clone(e.Lines)
			out = slices.Concat(out[:e.After], ins, out[e.After:])
		}
		res.New = joinLines(out, eol, final)
	}
	return res
}

func patchSetsOf(comp *yaml.Node, step string) *yaml.Node {
	if step == "" {
		return mapPath(comp, "spec", "patchSets")
	}
	pipeline := mapPath(comp, "spec", "pipeline")
	if pipeline == nil {
		return nil
	}
	for _, s := range pipeline.Content {
		if scalar(mapGet(s, "step")) == step {
			return mapPath(s, "input", "patchSets")
		}
	}
	return nil
}

// planResource decides how to pin one resource and returns the edit.
func planResource(it *fixItem, res, sets *yaml.Node, lines []string) *fixEdit {
	patches := mapGet(res, "patches")
	var namePatches []int
	if patches != nil && patches.Kind == yaml.SequenceNode {
		for i, p := range patches.Content {
			typ := scalar(mapGet(p, "type"))
			switch {
			case typ == "PatchSet":
				if setWritesName(sets, scalar(mapGet(p, "patchSetName"))) {
					it.Reason = "the name comes from patch set " + scalar(mapGet(p, "patchSetName"))
					return nil
				}
			case writesComposed[typ] && scalar(mapGet(p, "toFieldPath")) == "metadata.name":
				namePatches = append(namePatches, i)
			}
		}
	}
	switch {
	case len(namePatches) > 1:
		it.Reason = fmt.Sprintf("%d patches write metadata.name", len(namePatches))
		return nil
	case len(namePatches) == 1:
		return planPatchCopy(it, patches.Content[namePatches[0]], namePatches[0], lines)
	}
	return planLiteral(it, res, lines)
}

func setWritesName(sets *yaml.Node, name string) bool {
	if sets == nil || sets.Kind != yaml.SequenceNode {
		return false
	}
	for _, s := range sets.Content {
		if scalar(mapGet(s, "name")) != name {
			continue
		}
		if ps := mapGet(s, "patches"); ps != nil {
			for _, p := range ps.Content {
				if scalar(mapGet(p, "toFieldPath")) == "metadata.name" {
					return true
				}
			}
		}
	}
	return false
}

const annotationPath = "metadata.annotations[crossplane.io/external-name]"

func planPatchCopy(it *fixItem, patch *yaml.Node, idx int, lines []string) *fixEdit {
	start, end := patch.Line, lastLine(patch)
	if start < 1 || end > len(lines) {
		it.Reason = "cannot read the patch lines"
		return nil
	}
	to := mapGet(patch, "toFieldPath")
	block := slices.Clone(lines[start-1 : end])
	li := to.Line - start
	col := to.Column - 1
	tok := len(to.Value)
	if to.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0 {
		tok += 2
	}
	if li < 0 || li >= len(block) || col < 0 || col+tok > len(block[li]) || block[li][col:col+tok] != lineToken(to) {
		it.Reason = "cannot place the pin: unusual toFieldPath formatting"
		return nil
	}
	val := annotationPath
	if to.Style&yaml.DoubleQuotedStyle != 0 {
		val = `"` + val + `"`
	} else if to.Style&yaml.SingleQuotedStyle != 0 {
		val = "'" + val + "'"
	}
	block[li] = block[li][:col] + val + block[li][col+tok:]
	it.mode, it.patchIdx = "patch", idx
	it.Source = patchSource(patch)
	return &fixEdit{After: end, Lines: block}
}

func lineToken(n *yaml.Node) string {
	switch {
	case n.Style&yaml.DoubleQuotedStyle != 0:
		return `"` + n.Value + `"`
	case n.Style&yaml.SingleQuotedStyle != 0:
		return "'" + n.Value + "'"
	}
	return n.Value
}

func planLiteral(it *fixItem, res *yaml.Node, lines []string) *fixEdit {
	base := mapGet(res, "base")
	meta := mapGet(base, "metadata")
	nameKey, name := mapEntry(meta, "name")
	if name == nil || name.Kind != yaml.ScalarNode || name.Value == "" {
		it.Reason = "no deterministic name source (no metadata.name patch and no literal base name)"
		return nil
	}
	if meta.Style&yaml.FlowStyle != 0 {
		it.Reason = "metadata is written in flow style"
		return nil
	}
	if strings.Contains(name.Value, "{{") {
		it.Reason = "the base name is a template"
		return nil
	}
	lit := lineToken(name)
	it.mode = "literal"
	it.Source = fmt.Sprintf("base metadata.name literal %s", lit)
	_, anns := mapEntry(meta, "annotations")
	if anns != nil && anns.Kind == yaml.MappingNode && anns.Style&yaml.FlowStyle == 0 && len(anns.Content) > 0 {
		last := lastLine(anns)
		indent := strings.Repeat(" ", anns.Content[0].Column-1)
		return &fixEdit{After: last, Lines: []string{indent + "crossplane.io/external-name: " + lit}}
	}
	if anns != nil {
		it.Reason = "annotations are written in an unusual form"
		return nil
	}
	if name.Line != nameKey.Line || name.Line > len(lines) {
		it.Reason = "cannot place the annotation"
		return nil
	}
	indent := strings.Repeat(" ", nameKey.Column-1)
	return &fixEdit{After: lastLine(name), Lines: []string{indent + "annotations:", indent + "  crossplane.io/external-name: " + lit}}
}

// verifyFix re-parses the new text and checks that the only change is the
// added patch or annotation of each item.
func verifyFix(r fileFix) error {
	var oldDocs, newDocs []interface{}
	dec := func(data []byte) ([]interface{}, error) {
		d := yaml.NewDecoder(bytes.NewReader(data))
		var out []interface{}
		for {
			var v interface{}
			if err := d.Decode(&v); err != nil {
				if err == io.EOF {
					return out, nil
				}
				return nil, err
			}
			out = append(out, v)
		}
	}
	var err error
	if oldDocs, err = dec(r.Old); err != nil {
		return err
	}
	if newDocs, err = dec(r.New); err != nil {
		return fmt.Errorf("the edited file no longer parses: %w", err)
	}
	if len(oldDocs) != len(newDocs) {
		return fmt.Errorf("the number of documents changed")
	}
	for _, it := range r.Items {
		if !it.fixable() {
			continue
		}
		oldRes, e1 := genericResource(oldDocs[it.docIdx], it)
		newRes, e2 := genericResource(newDocs[it.docIdx], it)
		if e1 != nil || e2 != nil {
			return fmt.Errorf("cannot find %s after the edit", it.where())
		}
		switch it.mode {
		case "patch":
			ps, _ := newRes["patches"].([]interface{})
			op, _ := oldRes["patches"].([]interface{})
			if len(ps) != len(op)+1 {
				return fmt.Errorf("%s: expected one added patch", it.where())
			}
			added, _ := ps[it.patchIdx+1].(map[string]interface{})
			want := map[string]interface{}{}
			for k, v := range op[it.patchIdx].(map[string]interface{}) {
				want[k] = v
			}
			want["toFieldPath"] = annotationPath
			if !reflect.DeepEqual(added, want) {
				return fmt.Errorf("%s: the added patch differs from the name patch", it.where())
			}
			newRes["patches"] = append(slices.Clone(ps[:it.patchIdx+1]), ps[it.patchIdx+2:]...)
		case "literal":
			meta, _ := newRes["base"].(map[string]interface{})["metadata"].(map[string]interface{})
			anns, _ := meta["annotations"].(map[string]interface{})
			if anns == nil || anns["crossplane.io/external-name"] == nil {
				return fmt.Errorf("%s: the annotation was not added", it.where())
			}
			delete(anns, "crossplane.io/external-name")
			if len(anns) == 0 {
				if oldMeta, _ := oldRes["base"].(map[string]interface{})["metadata"].(map[string]interface{}); oldMeta["annotations"] == nil {
					delete(meta, "annotations")
				}
			}
		}
	}
	if !reflect.DeepEqual(oldDocs, newDocs) {
		return fmt.Errorf("the edit changed more than the added pin")
	}
	return nil
}

// genericResource finds the item's resource in a decoded Composition document.
func genericResource(doc interface{}, it fixItem) (map[string]interface{}, error) {
	d, _ := doc.(map[string]interface{})
	spec, _ := d["spec"].(map[string]interface{})
	var lists [][]interface{}
	if rs, ok := spec["resources"].([]interface{}); ok && it.Step == "" {
		lists = append(lists, rs)
	}
	steps, _ := spec["pipeline"].([]interface{})
	for _, s := range steps {
		sm, _ := s.(map[string]interface{})
		if sm["step"] != it.Step {
			continue
		}
		in, _ := sm["input"].(map[string]interface{})
		if rs, ok := in["resources"].([]interface{}); ok {
			lists = append(lists, rs)
		}
	}
	for _, l := range lists {
		for _, r := range l {
			if rm, ok := r.(map[string]interface{}); ok && rm["name"] == it.Res {
				return rm, nil
			}
		}
	}
	return nil, fmt.Errorf("not found")
}

// unifiedDiff writes the changes of an insert-only edit list in unified form.
func unifiedDiff(w io.Writer, st style, file string, old []string, edits []fixEdit) {
	if len(edits) == 0 {
		return
	}
	es := slices.Clone(edits)
	slices.SortFunc(es, func(a, b fixEdit) int { return a.After - b.After })
	fmt.Fprintln(w, st.bold("--- a/"+file))
	fmt.Fprintln(w, st.bold("+++ b/"+file))
	const ctx = 3
	added := 0
	for i := 0; i < len(es); {
		start := max(1, es[i].After-ctx+1)
		end := min(len(old), es[i].After+ctx)
		j := i + 1
		for j < len(es) && max(1, es[j].After-ctx+1) <= end+1 {
			end = min(len(old), es[j].After+ctx)
			j++
		}
		group := es[i:j]
		ins := 0
		for _, e := range group {
			ins += len(e.Lines)
		}
		fmt.Fprintln(w, st.wrap("36", fmt.Sprintf("@@ -%d,%d +%d,%d @@", start, end-start+1, start+added, end-start+1+ins)))
		gi := 0
		for ln := start; ln <= end; ln++ {
			fmt.Fprintln(w, " "+old[ln-1])
			for gi < len(group) && group[gi].After == ln {
				for _, l := range group[gi].Lines {
					fmt.Fprintln(w, st.green("+"+l))
				}
				gi++
			}
		}
		added += ins
		i = j
	}
}

// printFixPlan writes one line per fix, the diff, and the summary.
func printFixPlan(w io.Writer, st style, results []fileFix) (fixable, notFixable, suggestions int) {
	for _, r := range results {
		for _, it := range r.Items {
			if it.fixable() {
				fixable++
				fmt.Fprintf(w, "%s:%d %s (%s): added external-name pin from %s\n", it.File, it.Line, it.where(), it.Kind, it.Source)
			} else {
				notFixable++
				fmt.Fprintf(w, "%s:%d %s (%s): %s\n", it.File, it.Line, it.where(), it.Kind, st.yellow("not fixable: "+it.Reason))
			}
		}
		for _, s := range r.Suggestions {
			suggestions++
			fmt.Fprintf(w, "%s:%d %s/%s (%s): %s\n", s.File, s.Line, s.Comp, s.Step, s.Kind,
				"not edited (template). Add to the "+s.Kind+" in the template: metadata.annotations: crossplane.io/external-name: <the name you set for it>")
		}
	}
	for _, r := range results {
		if len(r.Edits) == 0 {
			continue
		}
		fmt.Fprintln(w)
		lines, _, _ := splitLines(r.Old)
		unifiedDiff(w, st, r.File, lines, r.Edits)
	}
	fmt.Fprintf(w, "\n%d fixable, %d not fixable, %d suggestions\n", fixable, notFixable, suggestions)
	return
}

// fileMode returns the permission bits of file, defaulting to 0644.
func fileMode(file string) os.FileMode {
	if fi, err := os.Stat(file); err == nil {
		return fi.Mode().Perm()
	}
	return 0o644
}

// runFix implements lint --fix: it prints what it would change, and with
// write applies it. It returns the exit code.
func runFix(path string, ex exceptions, opts lintOptions, write bool) int {
	st := newStyle(os.Stdout)
	type src struct {
		name string
		data []byte
	}
	var files []src
	var findings []lintFinding
	read := func(name string, data []byte) error {
		f, _, err := lintStream(name, bytes.NewReader(data), ex)
		findings = append(findings, f...)
		files = append(files, src{name, data})
		return err
	}
	if path == "-" {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return fail(err)
		}
		if err := read("stdin", data); err != nil {
			return fail(err)
		}
	} else {
		info, err := os.Stat(path)
		if err != nil {
			return fail(err)
		}
		names := []string{path}
		if info.IsDir() {
			names = yamlFiles(path, opts)
		}
		for _, n := range names {
			data, err := os.ReadFile(n)
			if err != nil {
				return fail(err)
			}
			if err := read(n, data); err != nil && !info.IsDir() {
				return fail(err)
			}
		}
	}
	addLines(findings)
	findings, _, _ = applyIgnores(findings)

	var results []fileFix
	for _, f := range files {
		r := planFileFix(f.name, f.data, findings)
		if len(r.Items) > 0 || len(r.Suggestions) > 0 {
			results = append(results, r)
		}
	}
	fixable, notFixable, suggestions := printFixPlan(os.Stdout, st, results)

	covered := map[string]bool{}
	for _, r := range results {
		for _, it := range r.Items {
			if it.fixable() {
				covered[it.File+"|"+it.Comp+"|"+it.Step+"|"+it.Res] = true
			}
		}
	}
	var leftover []lintFinding
	for _, f := range findings {
		if !f.Maybe && !covered[f.File+"|"+f.Comp+"|"+f.Step+"|"+f.Res] {
			leftover = append(leftover, f)
		}
	}

	if !write {
		if len(leftover) > 0 {
			fmt.Fprintln(os.Stdout, "\nLeft over (--fix does not change these):")
			printLintReport(os.Stdout, st, leftover, nil, linted, false)
		}
		if fixable > 0 {
			fmt.Fprintln(os.Stdout, "\nNothing was written. To apply these changes run: "+progName()+" lint --fix --apply")
		}
		if fixable+len(leftover)+suggestions > 0 {
			return 1
		}
		return 0
	}

	failed := false
	var rechecked []lintFinding
	for _, r := range results {
		if len(r.Edits) == 0 {
			continue
		}
		if err := verifyFix(r); err != nil {
			fmt.Fprintf(os.Stderr, "error: %s: not written, %v\n", r.File, err)
			failed = true
			continue
		}
		if err := os.WriteFile(r.File, r.New, fileMode(r.File)); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			failed = true
			continue
		}
		fmt.Printf("wrote %s\n", r.File)
		f, _, _ := lintStream(r.File, bytes.NewReader(r.New), ex)
		rechecked = append(rechecked, f...)
	}
	if failed {
		return 2
	}
	var remaining []lintFinding
	for _, f := range rechecked {
		if !f.Maybe {
			remaining = append(remaining, f)
		}
	}
	remaining = append(remaining, leftover...)
	if len(remaining) > 0 {
		fmt.Fprintln(os.Stdout, "\nStill left after the fixes:")
		addLines(remaining)
		printLintReport(os.Stdout, st, remaining, nil, linted, false)
		return 1
	}
	if notFixable+suggestions > 0 {
		return 1
	}
	fmt.Fprintln(os.Stdout, "Nothing left.")
	return 0
}
