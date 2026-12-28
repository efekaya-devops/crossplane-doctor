package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// kindUse is one managed resource kind the files use, compared with the
// provider release in the dataset.
type kindUse struct {
	APIVersion string   `json:"apiVersion"`
	Kind       string   `json:"kind"`
	Status     string   `json:"status"` // ok, newer, version-gone or gone
	Detail     string   `json:"detail,omitempty"`
	Files      []string `json:"files"`
}

type upgradeReport struct {
	Releases   []string  `json:"comparedWith"`
	Installed  []string  `json:"packagesInFiles"`
	Kinds      []kindUse `json:"kinds"`
	Unreadable int       `json:"templatedAndNotChecked"`
}

var (
	keyLine      = regexp.MustCompile(`^(\s*(?:- +)*)(apiVersion|kind):\s*(.*?)\s*$`)
	bareValue    = regexp.MustCompile(`^["']?([A-Za-z0-9./-]+)["']?(?:\s+#.*)?$`)
	providerPkg  = regexp.MustCompile(`provider-(?:family-)?(?:azure|aws|gcp)[a-z0-9-]*:v[0-9][A-Za-z0-9.-]*`)
	upjetGroup   = regexp.MustCompile(`(?:^|\.)(azure|aws|gcp)(\.m)?\.upbound\.io$`)
	configKinds  = []string{"ProviderConfig", "ClusterProviderConfig", "ProviderConfigUsage", "StoreConfig"}
	apiVerNumber = regexp.MustCompile(`^v(\d+)(?:(alpha|beta)(\d+))?$`)
)

// objectKinds finds the apiVersion and kind pairs in YAML text. It reads lines,
// not YAML, so it also sees the resources inside a go-template.
func objectKinds(text string) (pairs [][2]string, templated int) {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		m := keyLine.FindStringSubmatch(l)
		if m == nil || m[2] != "apiVersion" {
			continue
		}
		v := bareValue.FindStringSubmatch(m[3])
		if v == nil {
			if strings.Contains(m[3], "{{") {
				templated++
			}
			continue
		}
		kind, found := siblingKind(lines, i, len(m[1]))
		k := bareValue.FindStringSubmatch(kind)
		switch {
		case k != nil:
			pairs = append(pairs, [2]string{v[1], k[1]})
		case found && upjetGroup.MatchString(apiGroup(v[1])):
			templated++
		}
	}
	return pairs, templated
}

// siblingKind returns the kind key at column col in the same mapping as line i.
func siblingKind(lines []string, i, col int) (string, bool) {
	for _, dir := range []int{1, -1} {
		if dir == -1 && strings.Contains(lines[i][:col], "-") {
			break // apiVersion opens a list item, nothing above belongs to it
		}
		for j := i + dir; j >= 0 && j < len(lines); j += dir {
			t := strings.TrimSpace(lines[j])
			if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "{{") {
				continue
			}
			if m := keyLine.FindStringSubmatch(lines[j]); m != nil && len(m[1]) == col {
				opens := strings.Contains(m[1], "-")
				if m[2] == "kind" && !(dir == 1 && opens) {
					return m[3], true
				}
				break
			}
			if indent := len(lines[j]) - len(strings.TrimLeft(lines[j], " ")); indent < col {
				break
			}
		}
	}
	return "", false
}

// newerVersion reports whether Kubernetes version a is newer than b.
func newerVersion(a, b string) bool {
	rank := func(v string) [3]int {
		m := apiVerNumber.FindStringSubmatch(v)
		if m == nil {
			return [3]int{}
		}
		major, _ := strconv.Atoi(m[1])
		minor, _ := strconv.Atoi(m[3])
		return [3]int{map[string]int{"alpha": 1, "beta": 2, "": 3}[m[2]], major, minor}
	}
	ra, rb := rank(a), rank(b)
	return slices.Compare(ra[:], rb[:]) > 0
}

// compareKind says what happens to a kind on the provider release in the
// dataset; ok is false for kinds that are not a covered managed resource.
func compareKind(apiVersion, kind string) (u kindUse, ok bool) {
	group, ver, _ := strings.Cut(apiVersion, "/")
	m := upjetGroup.FindStringSubmatch(group)
	if m == nil || slices.Contains(configKinds, kind) {
		return u, false
	}
	u = kindUse{APIVersion: apiVersion, Kind: kind, Status: "ok"}
	rec, found := lookupRecord(apiVersion, kind)
	if !found {
		u.Status, u.Detail = "gone", "not in this release"
		for _, r := range allRecords() {
			ref := r.Cluster
			if m[2] != "" {
				ref = r.Namespaced
			}
			if ref.Kind == kind && r.Provider == "provider-upjet-"+m[1] {
				u.Detail += "; there is a " + ref.Group + "/" + kind
			}
		}
		return u, true
	}
	ref := rec.Cluster
	if ref.Group != group {
		ref = rec.Namespaced
	}
	if len(ref.Versions) == 0 {
		return u, true
	}
	newest := ref.Versions[0]
	for _, v := range ref.Versions {
		if newerVersion(v, newest) {
			newest = v
		}
	}
	switch {
	case !slices.Contains(ref.Versions, ver):
		u.Status, u.Detail = "version-gone", "this release has "+strings.Join(ref.Versions, ", ")
	case newest != ver:
		u.Status, u.Detail = "newer", newest+" exists; its fields can differ"
	}
	return u, true
}

func runUpgrade(dir string, opts lintOptions) (upgradeReport, error) {
	var rep upgradeReport
	for _, r := range allRecords() {
		if s := r.Provider + " " + r.ProviderVersion; !slices.Contains(rep.Releases, s) {
			rep.Releases = append(rep.Releases, s)
		}
	}
	files := []string{dir}
	if fi, err := os.Stat(dir); err != nil {
		return rep, err
	} else if fi.IsDir() {
		files = yamlFiles(dir, opts)
	}
	at := map[[2]string]int{}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return rep, err
		}
		for _, p := range providerPkg.FindAllString(string(data), -1) {
			if !slices.Contains(rep.Installed, p) {
				rep.Installed = append(rep.Installed, p)
			}
		}
		pairs, templated := objectKinds(string(data))
		rep.Unreadable += templated
		name, err := filepath.Rel(dir, f)
		if err != nil || name == "." {
			name = f
		}
		for _, p := range pairs {
			i, seen := at[p]
			if !seen {
				u, ok := compareKind(p[0], p[1])
				if !ok {
					continue
				}
				i = len(rep.Kinds)
				at[p] = i
				rep.Kinds = append(rep.Kinds, u)
			}
			if !slices.Contains(rep.Kinds[i].Files, name) {
				rep.Kinds[i].Files = append(rep.Kinds[i].Files, name)
			}
		}
	}
	slices.Sort(rep.Installed)
	slices.SortFunc(rep.Kinds, func(a, b kindUse) int {
		return strings.Compare(a.Kind+a.APIVersion, b.Kind+b.APIVersion)
	})
	return rep, nil
}

func (r upgradeReport) count(status string) (n int) {
	for _, k := range r.Kinds {
		if k.Status == status {
			n++
		}
	}
	return n
}

func printUpgrade(w io.Writer, st style, rep upgradeReport) {
	fmt.Fprintf(w, "Compared with %s.\n", strings.Join(rep.Releases, ", "))
	if len(rep.Installed) > 0 {
		fmt.Fprintln(w, wrap("These files install "+strings.Join(rep.Installed, ", ")+".", "", "", termWidth()))
	}
	for _, s := range []struct{ status, title string }{
		{"gone", st.red("Gone: this kind does not exist in that release")},
		{"version-gone", st.red("API version gone: change the apiVersion before you upgrade")},
		{"newer", st.yellow("Still there, but a newer API version exists")},
	} {
		if rep.count(s.status) == 0 {
			continue
		}
		fmt.Fprintf(w, "\n%s\n", s.title)
		for _, k := range rep.Kinds {
			if k.Status != s.status {
				continue
			}
			files := k.Files
			if len(files) > 3 {
				files = append(slices.Clone(files[:3]), fmt.Sprintf("and %d more", len(k.Files)-3))
			}
			fmt.Fprintf(w, "  %s  %s\n", st.bold(k.Kind), k.APIVersion)
			fmt.Fprintln(w, wrap(k.Detail+". In "+strings.Join(files, ", "), "      ", "      ", termWidth()))
		}
	}
	fmt.Fprintf(w, "\n%d kind(s) checked: %d gone, %d with an API version that is gone, %d with a newer version, %d the same.\n",
		len(rep.Kinds), rep.count("gone"), rep.count("version-gone"), rep.count("newer"), rep.count("ok"))
	if rep.Unreadable > 0 {
		fmt.Fprintf(w, "%d object(s) have a templated apiVersion or kind and were not checked; often that is the composite itself.\n", rep.Unreadable)
	}
	fmt.Fprintln(w, wrap("It compares kinds and API versions only. Changed fields, defaults and behaviour are not in it: read the release notes and render your Compositions against the new release.", "", "", termWidth()))
}

func cmdUpgrade(args []string) int {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("o", "text", "output format: text or json")
	var excludes multiFlag
	fs.Var(&excludes, "exclude", "leave out files or directories matching this glob (repeatable)")
	pos, err := parse(fs, args)
	if err == nil && *format != "text" && *format != "json" {
		err = errors.New("unknown output format " + strconv.Quote(*format) + " (want text or json)")
	}
	if err != nil || len(pos) > 1 {
		return badUsage("upgrade", errOr(err, "upgrade takes one directory or file"))
	}
	dir := "."
	if len(pos) == 1 {
		dir = pos[0]
	}
	rep, err := runUpgrade(dir, lintOptions{Exclude: excludes})
	if err != nil {
		return fail(err)
	}
	if len(rep.Kinds) == 0 {
		return fail(errors.New("no Azure, AWS or GCP managed resources found, so there is nothing to compare"))
	}
	if *format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return fail(err)
		}
	} else {
		printUpgrade(os.Stdout, newStyle(os.Stdout), rep)
	}
	if rep.count("gone")+rep.count("version-gone") > 0 {
		return 1
	}
	return 0
}
