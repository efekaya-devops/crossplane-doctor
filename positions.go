package main

import (
	"bytes"
	"errors"
	"io"
	"os"

	"gopkg.in/yaml.v3"
)

// yamlDocs parses file into its documents (root mapping nodes), keeping line
// numbers. A file that is not valid YAML yields what was read before the error.
func yamlDocs(file string) []*yaml.Node {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var out []*yaml.Node
	for {
		var n yaml.Node
		if err := dec.Decode(&n); err != nil {
			if errors.Is(err, io.EOF) {
				return out
			}
			return out
		}
		if n.Kind == yaml.DocumentNode && len(n.Content) == 1 {
			out = append(out, n.Content[0])
		}
	}
}

// mapGet returns the value node of key in a mapping node, or nil.
func mapGet(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func mapPath(m *yaml.Node, keys ...string) *yaml.Node {
	for _, k := range keys {
		m = mapGet(m, k)
	}
	return m
}

func scalar(n *yaml.Node) string {
	if n == nil {
		return ""
	}
	return n.Value
}

// resourceNode is a composed resource found in a Composition, with where it sits.
type resourceNode struct {
	Step string
	Node *yaml.Node // the mapping node of the resource
}

// compositionResources lists the composed resources of a Composition document
// that function-patch-and-transform (or legacy mode) declares inline, and the
// steps that other functions run.
func compositionResources(comp *yaml.Node) (res []resourceNode, steps map[string]*yaml.Node) {
	steps = map[string]*yaml.Node{}
	if legacy := mapPath(comp, "spec", "resources"); legacy != nil && legacy.Kind == yaml.SequenceNode {
		for _, r := range legacy.Content {
			res = append(res, resourceNode{"", r})
		}
	}
	pipeline := mapPath(comp, "spec", "pipeline")
	if pipeline == nil || pipeline.Kind != yaml.SequenceNode {
		return
	}
	for _, step := range pipeline.Content {
		name := scalar(mapGet(step, "step"))
		steps[name] = step
		input := mapGet(step, "input")
		if scalar(mapGet(input, "kind")) != "Resources" {
			continue
		}
		if rs := mapGet(input, "resources"); rs != nil && rs.Kind == yaml.SequenceNode {
			for _, r := range rs.Content {
				res = append(res, resourceNode{name, r})
			}
		}
	}
	return
}

// lineCache parses each file once.
type lineCache map[string][]*yaml.Node

func (c lineCache) docs(file string) []*yaml.Node {
	if d, ok := c[file]; ok {
		return d
	}
	d := yamlDocs(file)
	c[file] = d
	return d
}

// locateNode finds the resource (or step) of a finding in its Composition file.
func (c lineCache) locateNode(f lintFinding) *yaml.Node {
	if f.File == "" || f.Comp == "" {
		return nil
	}
	for _, doc := range c.docs(f.File) {
		if scalar(mapPath(doc, "metadata", "name")) != f.Comp || scalar(mapGet(doc, "kind")) != "Composition" {
			continue
		}
		res, steps := compositionResources(doc)
		for _, r := range res {
			if scalar(mapGet(r.Node, "name")) == f.Res && (f.Step == "" || r.Step == f.Step) {
				return r.Node
			}
		}
		if s, ok := steps[f.Step]; ok {
			return s
		}
		return doc
	}
	return nil
}

// locate is the line of locateNode, 0 when unknown.
func (c lineCache) locate(f lintFinding) int {
	if n := c.locateNode(f); n != nil {
		return n.Line
	}
	return 0
}

// addLines fills in Line for the findings whose file is a real file.
func addLines(findings []lintFinding) {
	cache := lineCache{}
	for i := range findings {
		if findings[i].Line == 0 {
			findings[i].Line = cache.locate(findings[i])
		}
	}
}
