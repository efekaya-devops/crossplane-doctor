package main

import (
	"embed"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

//go:embed dataset/*.json
var datasetFS embed.FS

// record is the subset of an identity-dataset record this tool uses.
type record struct {
	Provider        string   `json:"provider"`
	ProviderVersion string   `json:"providerVersion"`
	TerraformType   string   `json:"terraformType"`
	UpstreamFunc    string   `json:"upstreamFunc"`
	UpstreamArgs    []string `json:"upstreamArgs"`
	Identity        string   `json:"identity"`
	ExternalNameIs  string   `json:"externalNameIs"`
	BaseClass       string   `json:"baseClass"`
	IDTemplate      string   `json:"idTemplate"`
	CloudType       string   `json:"cloudResourceType"`
	// ExternalNameFrom says how to read the external name from a Terraform
	// state; ObserveFields are the forProvider fields that identify a resource.
	ExternalNameFrom string         `json:"externalNameFrom"`
	ObserveFields    []observeField `json:"observeFields"`
	Pinnable         bool           `json:"pinnable"`
	WedgeRisk        string         `json:"wedgeRisk"`
	WedgeReason      string         `json:"wedgeReason"`
	KnownIssues      []knownIssue   `json:"knownIssues"`
	Cluster          kindRef        `json:"cluster"`
	Namespaced       kindRef        `json:"namespaced"`
}

type knownIssue struct {
	URL     string `json:"url"`
	State   string `json:"state"`
	FixedIn string `json:"fixedIn"`
	Note    string `json:"note"`
}

type observeField struct {
	Field     string `json:"field"`
	Terraform string `json:"terraform"`
}

type kindRef struct {
	Group    string   `json:"group"`
	Kind     string   `json:"kind"`
	Versions []string `json:"versions"`
}

var (
	datasetOnce sync.Once
	datasetMap  map[string]*record
	datasetErr  error
)

// loadDataset returns every record keyed by group/kind for both the cluster
// and the namespaced group. The embedded files are read once.
func loadDataset() (map[string]*record, error) {
	datasetOnce.Do(func() { datasetMap, datasetErr = readDataset() })
	return datasetMap, datasetErr
}

func readDataset() (map[string]*record, error) {
	files, err := datasetFS.ReadDir("dataset")
	if err != nil {
		return nil, err
	}
	out := map[string]*record{}
	for _, f := range files {
		if filepath.Ext(f.Name()) != ".json" {
			continue
		}
		data, err := datasetFS.ReadFile(filepath.Join("dataset", f.Name()))
		if err != nil {
			return nil, err
		}
		var recs []record
		if err := json.Unmarshal(data, &recs); err != nil {
			return nil, fmt.Errorf("dataset/%s: %w", f.Name(), err)
		}
		for i := range recs {
			r := &recs[i]
			if r.Cluster.Group != "" {
				out[r.Cluster.Group+"/"+r.Cluster.Kind] = r
			}
			if r.Namespaced.Group != "" {
				out[r.Namespaced.Group+"/"+r.Namespaced.Kind] = r
			}
		}
	}
	return out, nil
}

// lookupRecord finds the dataset record for an apiVersion and kind.
func lookupRecord(apiVersion, kind string) (*record, bool) {
	ds, err := loadDataset()
	if err != nil {
		return nil, false
	}
	group, _, _ := strings.Cut(apiVersion, "/")
	r, ok := ds[group+"/"+kind]
	return r, ok
}

// allRecords returns every distinct record, sorted for determinism.
func allRecords() []*record {
	ds, err := loadDataset()
	if err != nil {
		return nil
	}
	seen := map[*record]bool{}
	out := make([]*record, 0, len(ds))
	for _, r := range ds {
		if seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, r)
	}
	// sort by provider then kind so output is stable
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return kindRefOf(out[i]).Kind < kindRefOf(out[j]).Kind
	})
	return out
}

// kindRefOf prefers the cluster group, which both API groups usually share.
func kindRefOf(r *record) kindRef {
	if r.Cluster.Group != "" {
		return r.Cluster
	}
	return r.Namespaced
}
