package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func runImport(t *testing.T, file string, opt importOptions) (string, []observed, map[string][]string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", file))
	if err != nil {
		t.Fatal(err)
	}
	res, err := readState(data)
	if err != nil {
		t.Fatal(err)
	}
	done, skipped := observeAll(res, opt)
	var b, sum bytes.Buffer
	if err := writeObserved(&b, done); err != nil {
		t.Fatal(err)
	}
	importSummary(&sum, done, skipped)
	if out := b.String() + sum.String(); strings.Contains(out, "SECRET") {
		t.Errorf("a secret from the state is in the output:\n%s", out)
	}
	return b.String(), done, skipped
}

func TestImport(t *testing.T) {
	type want struct{ kind, extName, fields, checks string }
	for file, wants := range map[string]map[string]want{
		"show.json": {
			"azurerm_storage_account.logs":          {"storage.azure.m.upbound.io Account logs", "shoplogs", `{"resourceGroupName":"rg-shop"}`, ""},
			"azurerm_linux_function_app.api":        {"web.azure.m.upbound.io LinuxFunctionApp api", "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg-shop/providers/Microsoft.Web/sites/shop-api", `{}`, ""},
			"azurerm_storage_container.old":         {"storage.azure.m.upbound.io Container old", "raw", `{}`, "external-name can be wrong|storageAccountId yourself"},
			"azurerm_key_vault_secret.db":           {"keyvault.azure.m.upbound.io Secret db", "db/0123abcd", `{"keyVaultId":"/subscriptions/x/resourceGroups/rg-shop/providers/Microsoft.KeyVault/vaults/kv-shop"}`, ""},
			`module.net.azurerm_subnet.this["app"]`: {"network.azure.m.upbound.io Subnet net-this-app", "app", `{"resourceGroupName":"rg-shop","virtualNetworkName":"vnet"}`, ""},
		},
		"terraform.tfstate": {
			"aws_vpc.main":                     {"ec2.aws.m.upbound.io VPC main", "vpc-0abc", `{"region":"eu-west-1"}`, ""},
			"aws_iam_role.ci":                  {"iam.aws.m.upbound.io Role ci", "ci", `{}`, ""},
			"aws_iam_policy.ci":                {"iam.aws.m.upbound.io Policy ci", "ci-policy", `{"path":"/team/"}`, ""},
			"aws_kms_alias.k":                  {"kms.aws.m.upbound.io Alias k", "shop/db", `{"region":"eu-west-1"}`, ""},
			"module.net.aws_subnet.private[0]": {"ec2.aws.m.upbound.io Subnet net-private-0", "subnet-0", `{"region":"eu-west-1"}`, ""},
			"aws_route.out":                    {"ec2.aws.m.upbound.io Route out", "r-rtb-01080289494", `{"destinationCidrBlock":"0.0.0.0/0","routeTableId":"rtb-0"}`, "region yourself"},
		},
	} {
		out, done, skipped := runImport(t, file, importOptions{namespace: "infra"})
		if len(done) != len(wants) || len(skipped) != 1 {
			t.Errorf("%s: %d written, skipped %v", file, len(done), skipped)
		}
		for _, o := range done {
			w, ok := wants[o.address]
			if !ok {
				t.Errorf("%s: unexpected %s", file, o.address)
				continue
			}
			group, _, _ := strings.Cut(o.mr.APIVersion, "/")
			fields, _ := json.Marshal(o.mr.Spec.ForProvider)
			got := want{group + " " + o.mr.Kind + " " + o.mr.Metadata.Name, o.mr.Metadata.Annotations[annExtName], string(fields), w.checks}
			if got != w {
				t.Errorf("%s:\n got %+v\nwant %+v", o.address, got, w)
			}
			checks := strings.Join(o.checks, "\n")
			if (w.checks == "") != (checks == "") {
				t.Errorf("%s: checks %q", o.address, checks)
			}
			for _, c := range strings.Split(w.checks, "|") {
				if !strings.Contains(checks, c) {
					t.Errorf("%s: no check %q in %q", o.address, c, checks)
				}
			}
		}
		dec := yaml.NewDecoder(strings.NewReader(out))
		for range done {
			var mr observedMR
			if err := dec.Decode(&mr); err != nil || len(mr.Spec.ManagementPolicies) != 1 || mr.Spec.ManagementPolicies[0] != "Observe" || mr.Metadata.Namespace != "infra" {
				t.Fatalf("%s: not an Observe-only resource: %v %+v", file, err, mr)
			}
		}
	}
}

func TestImportClusterScoped(t *testing.T) {
	_, done, _ := runImport(t, "terraform.tfstate", importOptions{providerConfig: "prod", region: "eu-central-1"})
	for _, o := range done {
		if strings.Contains(o.mr.APIVersion, ".m.") || o.mr.Metadata.Namespace != "" || o.mr.Spec.ProviderConfigRef.Kind != "" || len(o.checks) != 0 {
			t.Errorf("%s: %+v %v", o.address, o.mr, o.checks)
		}
	}
}

// Every rule in the dataset must be one this version understands, and every
// template must give back the name it was built from.
func TestImportRules(t *testing.T) {
	for _, r := range allRecords() {
		if r.ExternalNameFrom == "" {
			continue
		}
		attrs := map[string]any{"id": "a/b/c/d"}
		if r.ExternalNameFrom == "template" {
			attrs["id"] = placeholderRe.ReplaceAllStringFunc(r.IDTemplate, func(s string) string {
				if s == "{name}" {
					return "the-name"
				}
				return "x"
			})
		}
		if list, ok := strings.CutPrefix(r.ExternalNameFrom, "attributes:"); ok {
			for _, a := range strings.Split(list, ",") {
				attrs[a] = "v"
			}
		}
		name, _, ok := externalNameOf(r, attrs)
		if !ok || r.ExternalNameFrom == "template" && name != "the-name" {
			t.Errorf("%s (%s): got %q from %v", r.TerraformType, r.ExternalNameFrom, name, attrs["id"])
		}
	}
}

// upjet cuts this name at the last dash. The import keeps the whole name and says so.
func TestImportNameWithSeparator(t *testing.T) {
	r := matchRecords("aws_appsync_datasource")[0]
	name, problem, ok := externalNameOf(r, map[string]any{"id": "abc-123-my-source", "api_id": "abc-123"})
	if !ok || name != "my-source" || !strings.Contains(problem, `"source"`) {
		t.Errorf("got %q, %q", name, problem)
	}
}

func TestReadStateErrors(t *testing.T) {
	for in, want := range map[string]string{
		`SECRET not json`: "not valid JSON",
		`{"format_version":"1.2","planned_values":{}}`: "no state",
		`{"version":3,"modules":[]}`:                   "not a Terraform state",
	} {
		_, err := readState([]byte(in))
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v", in, err)
		}
	}
}

func TestObjectNameIsUnique(t *testing.T) {
	used := map[string]bool{}
	long := strings.Repeat("a", 80)
	seen := map[string]bool{}
	for _, a := range []string{"aws_vpc.a_b", "aws_vpc.a-b", "aws_vpc." + long, "aws_vpc." + long + "b", `aws_vpc.x["é"]`, `aws_vpc.x["ü"]`} {
		n := objectName(tfResource{address: a, tfType: "aws_vpc"}, used, "VPC")
		if seen[n] || len(n) > 63 || n == "" || strings.HasPrefix(n, "-") {
			t.Errorf("%s: bad name %q", a, n)
		}
		seen[n] = true
	}
}
