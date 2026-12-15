package main

import "testing"

func TestLoadDataset(t *testing.T) {
	ds, err := loadDataset()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[*record]bool{}
	for _, r := range ds {
		seen[r] = true
	}
	if len(seen) != 2292 {
		t.Errorf("got %d distinct records, want 2292", len(seen))
	}
	cases := []struct{ key, terraformType string }{
		{"web.azure.upbound.io/LinuxWebApp", "azurerm_linux_web_app"},
		{"web.azure.m.upbound.io/LinuxWebApp", "azurerm_linux_web_app"},
		{"ec2.aws.upbound.io/Subnet", "aws_subnet"},
		{"ec2.aws.m.upbound.io/Subnet", "aws_subnet"},
		{"storage.gcp.upbound.io/Bucket", "google_storage_bucket"},
		{"storage.gcp.m.upbound.io/Bucket", "google_storage_bucket"},
	}
	for _, c := range cases {
		r, ok := ds[c.key]
		if !ok {
			t.Errorf("%s: not found", c.key)
			continue
		}
		if r.TerraformType != c.terraformType {
			t.Errorf("%s: terraformType = %q, want %q", c.key, r.TerraformType, c.terraformType)
		}
	}
}

func TestLookupRecord(t *testing.T) {
	r, ok := lookupRecord("web.azure.upbound.io/v1beta1", "LinuxWebApp")
	if !ok || r.Identity != "templated" {
		t.Errorf("LinuxWebApp lookup failed: ok=%v rec=%+v", ok, r)
	}
	if _, ok := lookupRecord("platform.example.com/v1", "XDatabase"); ok {
		t.Error("unexpected record for platform.example.com/XDatabase")
	}
}
