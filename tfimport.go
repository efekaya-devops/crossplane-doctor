package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// tfResource is one managed resource instance from a Terraform state.
type tfResource struct {
	address   string
	tfType    string
	attrs     map[string]any
	sensitive map[string]bool
}

// observed is the Observe-only managed resource for one tfResource. checks
// says what the state did not settle.
type observed struct {
	address string
	mr      observedMR
	version string // the provider version the manifest is written for
	checks  []string
}

type observedMR struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name        string            `yaml:"name"`
		Namespace   string            `yaml:"namespace,omitempty"`
		Annotations map[string]string `yaml:"annotations"`
	} `yaml:"metadata"`
	Spec struct {
		ManagementPolicies []string        `yaml:"managementPolicies"`
		ForProvider        map[string]any  `yaml:"forProvider"`
		ProviderConfigRef  *providerConfig `yaml:"providerConfigRef,omitempty"`
	} `yaml:"spec"`
}

type providerConfig struct {
	Kind string `yaml:"kind,omitempty"`
	Name string `yaml:"name"`
}

type importOptions struct {
	namespace      string // empty: the cluster-scoped kinds
	providerConfig string
	region         string
}

// cmdImport writes Observe-only managed resources for a Terraform state.
func cmdImport(args []string) int {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	namespace := fs.String("n", "default", "namespace for the managed resources")
	clusterScoped := fs.Bool("cluster-scoped", false, "write the cluster-scoped (v1) kinds")
	pc := fs.String("provider-config", "", "name of the provider config to use")
	region := fs.String("region", "", "AWS region for resources whose state does not name one")
	var only multiFlag
	fs.Var(&only, "type", "only this Terraform type (repeatable)")
	pos, err := parse(fs, args)
	if err != nil || len(pos) != 1 {
		return badUsage("import", errOr(err, "import needs exactly one argument: a Terraform state file, or - for stdin"))
	}
	var data []byte
	if pos[0] == "-" {
		data, err = io.ReadAll(os.Stdin)
	} else {
		data, err = os.ReadFile(pos[0])
	}
	if err != nil {
		return fail(err)
	}
	resources, err := readState(data)
	if err != nil {
		return fail(err)
	}
	if len(only) > 0 {
		resources = slices.DeleteFunc(resources, func(r tfResource) bool { return !slices.Contains(only, r.tfType) })
	}
	opt := importOptions{namespace: *namespace, providerConfig: *pc, region: *region}
	if *clusterScoped {
		opt.namespace = ""
	} else if opt.namespace == "" {
		return badUsage("import", "-n needs a namespace; use --cluster-scoped for the cluster-scoped kinds")
	}
	done, skipped := observeAll(resources, opt)
	if err := writeObserved(os.Stdout, done); err != nil {
		return fail(err)
	}
	return importSummary(os.Stderr, done, skipped)
}

// importSummary reports what was written and what was not, and returns the
// exit code: 0 only when every resource was written without open points.
func importSummary(w io.Writer, done []observed, skipped map[string][]string) int {
	check := 0
	for _, o := range done {
		if len(o.checks) > 0 {
			check++
		}
	}
	fmt.Fprintf(w, "%d read-only resources written, %d of them to check first (look for CHECK).\n", len(done), check)
	versions := map[string]bool{}
	for _, o := range done {
		versions[o.version] = true
	}
	for _, v := range sortedKeys(versions) {
		fmt.Fprintf(w, "Written for %s; an older provider can have other API versions and fields.\n", v)
	}
	reasons := make([]string, 0, len(skipped))
	n := 0
	for r := range skipped {
		reasons = append(reasons, r)
		n += len(skipped[r])
	}
	sort.Strings(reasons)
	if n > 0 {
		fmt.Fprintf(w, "%d not written:\n", n)
	}
	for _, r := range reasons {
		fmt.Fprintf(w, "  %s\n", r)
		for _, a := range skipped[r] {
			fmt.Fprintf(w, "    %s\n", a)
		}
	}
	if len(done) == 0 && n == 0 {
		return fail(errors.New("the state has no managed resources"))
	}
	if check > 0 || n > 0 {
		return 1
	}
	return 0
}

// readState reads `terraform show -json` output or a raw state file (version 4).
func readState(data []byte) ([]tfResource, error) {
	var s struct {
		FormatVersion string `json:"format_version"`
		Version       int    `json:"version"`
		Values        *struct {
			RootModule stateModule `json:"root_module"`
		} `json:"values"`
		Resources []struct {
			Module, Mode, Type, Name string
			Instances                []struct {
				IndexKey   any             `json:"index_key"`
				Deposed    string          `json:"deposed"`
				Attributes map[string]any  `json:"attributes"`
				Sensitive  json.RawMessage `json:"sensitive_attributes"`
			}
		} `json:"resources"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&s); err != nil {
		// The parser's own message can quote the input, and a state holds secrets.
		return nil, errors.New("not a Terraform state: it is not valid JSON")
	}
	var out []tfResource
	switch {
	case s.Values != nil:
		s.Values.RootModule.collect(&out)
	case s.Version == 4:
		for _, r := range s.Resources {
			if r.Mode != "managed" {
				continue
			}
			for _, in := range r.Instances {
				if in.Deposed != "" {
					continue
				}
				addr := r.Type + "." + r.Name
				if r.Module != "" {
					addr = r.Module + "." + addr
				}
				switch k := in.IndexKey.(type) {
				case string:
					addr += "[" + strconv.Quote(k) + "]"
				case json.Number:
					addr += "[" + k.String() + "]"
				}
				out = append(out, tfResource{addr, r.Type, in.Attributes, sensitivePaths(in.Sensitive)})
			}
		}
	case s.FormatVersion != "":
		// An empty state has no values; a plan has planned_values instead.
		return nil, errors.New("no state in this file: use the output of `terraform show -json`, without a plan file")
	default:
		return nil, errors.New("not a Terraform state: want `terraform show -json` output or a state file of version 4")
	}
	return out, nil
}

type stateModule struct {
	Resources []struct {
		Address    string         `json:"address"`
		Mode       string         `json:"mode"`
		Type       string         `json:"type"`
		DeposedKey string         `json:"deposed_key"`
		Values     map[string]any `json:"values"`
		Sensitive  map[string]any `json:"sensitive_values"`
	} `json:"resources"`
	ChildModules []stateModule `json:"child_modules"`
}

func (m stateModule) collect(out *[]tfResource) {
	for _, r := range m.Resources {
		if r.Mode != "managed" || r.DeposedKey != "" {
			continue
		}
		sens := map[string]bool{}
		for k, v := range r.Sensitive {
			if v == true {
				sens[k] = true
			}
		}
		*out = append(*out, tfResource{r.Address, r.Type, r.Values, sens})
	}
	for _, c := range m.ChildModules {
		c.collect(out)
	}
}

// sensitivePaths returns the top-level attributes a raw state marks sensitive:
// [[{"type":"get_attr","value":"password"}], ...].
func sensitivePaths(raw json.RawMessage) map[string]bool {
	out := map[string]bool{}
	var paths [][]struct{ Value any }
	if json.Unmarshal(raw, &paths) == nil {
		for _, p := range paths {
			if len(p) > 0 {
				if s, ok := p[0].Value.(string); ok {
					out[s] = true
				}
			}
		}
	}
	return out
}

// observeAll turns every resource it has a rule for into a managed resource.
// The rest is returned as addresses per reason.
func observeAll(resources []tfResource, opt importOptions) ([]observed, map[string][]string) {
	byType := map[string]*record{}
	for _, r := range allRecords() {
		byType[r.TerraformType] = r
	}
	var done []observed
	skipped := map[string][]string{}
	used := map[string]bool{}
	for _, res := range resources {
		rec := byType[res.tfType]
		if rec == nil {
			skipped["no kind for this type in the Azure, AWS and GCP providers"] = append(skipped["no kind for this type in the Azure, AWS and GCP providers"], res.address)
			continue
		}
		ref := rec.Namespaced
		if opt.namespace == "" {
			ref = rec.Cluster
		}
		name, problem, ok := externalNameOf(rec, res.attrs)
		if !ok || ref.Group == "" {
			why := "external name can't be read from the state; look the kind up with '" + progName() + " explain'"
			skipped[why] = append(skipped[why], res.address)
			continue
		}
		o := observed{address: res.address, version: rec.Provider + " " + rec.ProviderVersion}
		if problem != "" {
			o.checks = append(o.checks, problem)
		}
		o.mr.APIVersion = ref.Group + "/" + ref.Versions[len(ref.Versions)-1]
		o.mr.Kind = ref.Kind
		o.mr.Metadata.Name = objectName(res, used, ref.Kind)
		o.mr.Metadata.Namespace = opt.namespace
		o.mr.Metadata.Annotations = map[string]string{annExtName: name}
		o.mr.Spec.ManagementPolicies = []string{"Observe"}
		o.mr.Spec.ForProvider = map[string]any{}
		for _, f := range rec.ObserveFields {
			v, problem := observeValue(rec, f, res, opt)
			if problem != "" {
				o.checks = append(o.checks, "set spec.forProvider."+f.Field+" yourself: "+problem)
			} else if v != nil {
				o.mr.Spec.ForProvider[f.Field] = v
			}
		}
		if opt.providerConfig != "" {
			o.mr.Spec.ProviderConfigRef = &providerConfig{Name: opt.providerConfig}
			if opt.namespace != "" {
				o.mr.Spec.ProviderConfigRef.Kind = "ClusterProviderConfig"
			}
		}
		done = append(done, o)
	}
	return done, skipped
}

// externalNameOf reads the external name from a state the way the provider
// does; the dataset's externalNameFrom says how. problem is set when the name
// needs a look, ok is false when there is none.
func externalNameOf(r *record, attrs map[string]any) (name, problem string, ok bool) {
	id, _ := attrs["id"].(string)
	switch from := r.ExternalNameFrom; {
	case from == "id":
		name = id
	case from == "template":
		upstream := cutTemplate(r.IDTemplate, id)
		name = matchTemplate(r.IDTemplate, id, attrs)
		switch {
		case name == "":
			name = upstream
			problem = "the ID in the state doesn't look like " + r.IDTemplate + ", so the external-name can be wrong"
		case name != upstream:
			problem = "the provider reads this name back as " + strconv.Quote(upstream) + ", so it can change the annotation"
		}
	case strings.HasPrefix(from, "id:last:"):
		n, err := strconv.Atoi(strings.TrimPrefix(from, "id:last:"))
		parts := strings.Split(id, "/")
		if err != nil || n < 1 || len(parts) < n {
			return "", "", false
		}
		name = strings.Join(parts[len(parts)-n:], "/")
	case strings.HasPrefix(from, "id:trim:"):
		name = strings.TrimPrefix(id, strings.TrimPrefix(from, "id:trim:"))
	case strings.HasPrefix(from, "attributes:"):
		var parts []string
		for _, a := range strings.Split(strings.TrimPrefix(from, "attributes:"), ",") {
			if s, _ := attrs[a].(string); s != "" {
				parts = append(parts, s)
			}
		}
		name = strings.Join(parts, "/")
	}
	return name, problem, name != ""
}

// cutTemplate mirrors upjet's GetExternalNameFromTemplated: it only looks at
// the characters around the external name in the template.
func cutTemplate(tmpl, id string) string {
	left, right, _ := strings.Cut(tmpl, "{name}")
	if left != "" {
		sep := left[len(left)-1:]
		if right == "" {
			return id[strings.LastIndex(id, sep)+1:]
		}
		parts := strings.SplitN(id, sep, strings.Count(left, sep)+1)
		id = parts[len(parts)-1]
	}
	if right != "" {
		id, _, _ = strings.Cut(id, right[:1])
	}
	return id
}

var placeholderRe = regexp.MustCompile(`\{[^{}]*\}`)

// matchTemplate reads the external name by matching the whole ID, with the
// values the state has filled in. It returns "" when the ID has another shape,
// for example one written by another major version of the Terraform provider.
func matchTemplate(tmpl, id string, attrs map[string]any) string {
	var b strings.Builder
	last := 0
	for _, m := range placeholderRe.FindAllStringIndex(tmpl, -1) {
		b.WriteString(regexp.QuoteMeta(tmpl[last:m[0]]))
		last = m[1]
		token := tmpl[m[0]+1 : m[1]-1]
		if token == "name" {
			b.WriteString("(?P<name>.+)")
		} else if v, _ := attrs[strings.TrimPrefix(token, "param.")].(string); v != "" {
			b.WriteString("(?:" + regexp.QuoteMeta(v) + "|.*?)")
		} else {
			b.WriteString(".*?")
		}
	}
	b.WriteString(regexp.QuoteMeta(tmpl[last:]))
	re, err := regexp.Compile("(?is)^" + b.String() + "$")
	if err != nil {
		return ""
	}
	if m := re.FindStringSubmatch(id); m != nil {
		return m[re.SubexpIndex("name")]
	}
	return ""
}

// observeValue returns the value of one identifying field, or what is wrong
// with it. nil without a problem means the state has it unset.
func observeValue(r *record, f observeField, res tfResource, opt importOptions) (any, string) {
	v, present := res.attrs[f.Terraform]
	if res.sensitive[f.Terraform] {
		return nil, "the state marks it as sensitive"
	}
	if v == nil || v == "" {
		if f.Terraform == "region" && r.Provider == "provider-upjet-aws" {
			if region := arnRegion(res.attrs["arn"]); region != "" {
				return region, ""
			}
			if opt.region != "" {
				return opt.region, ""
			}
			return nil, "the state has no region (or pass --region)"
		}
		// The provider falls back to its own project, and an optional field may be unset.
		if f.Terraform == "project" || present && !strings.Contains(r.IDTemplate, "{"+f.Terraform+"}") {
			return nil, ""
		}
		return nil, "the state doesn't have it"
	}
	switch x := v.(type) {
	case string, bool:
		return x, ""
	case json.Number:
		return yamlNumber(x), ""
	case []any:
		for _, e := range x {
			if _, ok := e.(string); !ok {
				return nil, "it is a nested block"
			}
		}
		if len(x) == 0 {
			return nil, ""
		}
		return x, ""
	}
	return nil, "it is a nested block"
}

func yamlNumber(n json.Number) any {
	if i, err := n.Int64(); err == nil {
		return i
	}
	f, _ := n.Float64()
	return f
}

// arnRegion returns the region part of an ARN, or "".
func arnRegion(arn any) string {
	s, _ := arn.(string)
	if p := strings.SplitN(s, ":", 6); len(p) == 6 && p[0] == "arn" {
		return p[3]
	}
	return ""
}

var notDNSRe = regexp.MustCompile(`[^a-z0-9]+`)

// objectName makes a Kubernetes name from a Terraform address, unique per kind:
// module.net.azurerm_subnet.this["app"] becomes net-this-app.
func objectName(res tfResource, used map[string]bool, kind string) string {
	s := strings.Replace("."+res.address, "."+res.tfType+".", ".", 1)
	s = strings.ReplaceAll(s, ".module.", ".")
	s = strings.Trim(notDNSRe.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if s == "" || len(s) > 63 || used[kind+"/"+s] {
		h := fnv.New32a()
		h.Write([]byte(res.address))
		s = strings.Trim(s[:min(len(s), 54)], "-") + fmt.Sprintf("-%08x", h.Sum32())
		s = strings.TrimPrefix(s, "-")
	}
	used[kind+"/"+s] = true
	return s
}

// writeObserved writes the manifests. Only the external name and the
// identifying fields come from the state, never another attribute.
func writeObserved(w io.Writer, all []observed) error {
	for _, o := range all {
		fmt.Fprintf(w, "---\n# %s\n", oneLine(o.address))
		for _, c := range o.checks {
			fmt.Fprintf(w, "# CHECK: %s\n", oneLine(c))
		}
		enc := yaml.NewEncoder(w)
		enc.SetIndent(2)
		if err := enc.Encode(o.mr); err != nil {
			return err
		}
	}
	return nil
}

func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f || r == 0x85 || r == 0x2028 || r == 0x2029 {
			return ' '
		}
		return r
	}, s)
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
