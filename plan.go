package main

import (
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

// planFile is what `scan --write-plan` writes and `fix --file` reads: the
// stuck resources of one cluster, to edit by hand before fixing them.
type planFile struct {
	Cluster   planCluster `json:"cluster"`
	Resources []planEntry `json:"resources"`
}

type planCluster struct {
	Context string `json:"context"`
	Server  string `json:"server"`
}

type planEntry struct {
	Resource         string   `json:"resource"` // plural.group/name
	Namespace        string   `json:"namespace,omitempty"`
	Problems         []string `json:"problems,omitempty"`
	ExternalName     string   `json:"externalName"`
	RemoveFinalizers bool     `json:"removeFinalizers,omitempty"`
}

const planHeader = `# crossplane-doctor fix plan, generated %s
#
# Edit this file, then run:
#   %s fix --file <this file>            (dry run: shows every step)
#   %s fix --file <this file> --apply    (performs them)
#
# - Delete the entries you do not want to touch.
# - externalName: the real name or ID of the cloud resource. Fill it in where
#   it is empty (the cloud assigns the ID, so it cannot be guessed).
# - removeFinalizers: true allows the last-resort finalizer removal for that
#   entry, and only together with --remove-finalizers on the command line.
# - The plan only applies to the cluster named below.
`

// writePlan writes entries to file. needsName gives, per entry index, a
// lookup hint to show above entries whose externalName is empty.
func writePlan(file string, cluster clusterInfo, entries []planEntry, hints map[int]string) error {
	var b strings.Builder
	p := progName()
	fmt.Fprintf(&b, planHeader, time.Now().UTC().Format(time.RFC3339), p, p)
	head, err := yaml.Marshal(planFile{Cluster: planCluster{Context: cluster.Context, Server: cluster.Host}})
	if err != nil {
		return err
	}
	// planFile marshals "resources: null" for an empty list; write our own.
	b.WriteString(strings.Replace(string(head), "resources: null\n", "", 1))
	b.WriteString("resources:\n")
	for i, e := range entries {
		if e.ExternalName == "" {
			b.WriteString("  # TODO: fill in externalName.")
			if h := hints[i]; h != "" {
				b.WriteString(" Look it up: " + h)
			}
			b.WriteString("\n")
		}
		b.WriteString("  - resource: " + yq(e.Resource) + "\n")
		if e.Namespace != "" {
			b.WriteString("    namespace: " + yq(e.Namespace) + "\n")
		}
		if len(e.Problems) > 0 {
			b.WriteString("    problems: [" + strings.Join(e.Problems, ", ") + "]\n")
		}
		b.WriteString("    externalName: " + yq(e.ExternalName) + "\n")
		b.WriteString("    removeFinalizers: false\n")
	}
	return os.WriteFile(file, []byte(b.String()), 0o644)
}

// yq quotes a string for YAML only when it needs it.
func yq(s string) string {
	out, err := yaml.Marshal(s)
	if err != nil {
		return strconv.Quote(s)
	}
	return strings.TrimSpace(string(out))
}

func readPlan(file string) (planFile, error) {
	var p planFile
	data, err := os.ReadFile(file)
	if err != nil {
		return p, err
	}
	if err := yaml.UnmarshalStrict(data, &p); err != nil {
		return p, fmt.Errorf("%s: %w", file, err)
	}
	for i, e := range p.Resources {
		if !strings.Contains(e.Resource, "/") {
			return p, fmt.Errorf("%s: entry %d: resource %q must look like plural.group/name", file, i+1, e.Resource)
		}
	}
	return p, nil
}

// filter selects resources for scan: all set fields must match.
type filter struct {
	kind, ns, glob string
	problems       []string
}

func (f filter) typeMatches(t mrType) bool {
	if f.kind == "" {
		return true
	}
	k := strings.ToLower(f.kind)
	return k == strings.ToLower(t.kind) || k == t.singular || k == t.gvr.Resource || k == t.gvr.Resource+"."+t.gvr.Group
}

func (f filter) resourceMatches(t mrType, name, ns string, codes []string) bool {
	if f.ns != "" && (!t.namespaced || ns != f.ns) {
		return false
	}
	if f.glob != "" {
		if ok, _ := path.Match(f.glob, name); !ok {
			return false
		}
	}
	if len(f.problems) == 0 {
		return true
	}
	for _, c := range codes {
		for _, w := range f.problems {
			if c == w {
				return true
			}
		}
	}
	return false
}
