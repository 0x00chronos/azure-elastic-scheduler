package azurevm

import (
	"context"
	"encoding/json"
	"path"
	"strings"
	"testing"
)

func TestResourceNamesKeepRandomSuffixWithinAzureLimit(t *testing.T) {
	operation := "0123456789abcdef0123456789abcdef"
	for _, vmName := range []string{"w", strings.Repeat("w", 57), "w" + strings.Repeat("-", 55) + "w"} {
		for _, kind := range []string{"nic", "os", "data-0", "data-63"} {
			name := resourceName(vmName, kind, operation)
			if len(name) > 80 || !strings.HasSuffix(name, "-"+kind+"-"+operation) {
				t.Fatalf("unsafe resource name %q (%d chars)", name, len(name))
			}
			if !strings.HasPrefix(name, "w") {
				t.Fatalf("lost valid prefix: %q", name)
			}
		}
	}
	c := testConfig()
	c.VM.Name = strings.Repeat("w", 57)
	vm := BuildVM(c, testMaterial(t), "/nic", operation)
	names := []string{*vm.Properties.StorageProfile.OSDisk.Name}
	for _, disk := range vm.Properties.StorageProfile.DataDisks {
		names = append(names, *disk.Name)
	}
	seen := map[string]bool{}
	for _, name := range names {
		if len(name) > 80 || seen[name] || !strings.HasSuffix(name, operation) {
			t.Fatalf("invalid or duplicate disk name: %q", name)
		}
		seen[name] = true
	}
}

func TestCreateSupportsMaximumVMNameWithoutOversizedNIC(t *testing.T) {
	c := testConfig()
	c.VM.Name = strings.Repeat("w", 57)
	steps := createSteps()
	for _, i := range []int{0, 2, 3, 4} {
		steps[i].path = ""
	}
	service, records := mockedService(t, steps)
	result, err := service.Create(context.Background(), c, testMaterial(t))
	if err != nil {
		t.Fatal(err)
	}
	nicName := path.Base(result.NICID)
	if len(nicName) > 80 || !strings.HasSuffix(nicName, result.OperationID) {
		t.Fatalf("invalid NIC name: %q", nicName)
	}
	if path.Base(result.VMID) != c.VM.Name {
		t.Fatal("VM resource name unexpectedly truncated")
	}
	if (*records)[2].path != (*records)[3].path || !strings.HasSuffix((*records)[3].path, nicName) {
		t.Fatal("NIC existence check and create target differ")
	}
}

func TestPlanIsOfflineSummaryWithoutPrivateMaterial(t *testing.T) {
	c := testConfig()
	c.Auth.Type = "service_principal"
	c.Auth.ClientSecretEnv = "AES_TEST_SECRET_MARKER"
	t.Setenv(c.Auth.ClientSecretEnv, "secret-value-do-not-print")
	c.VM.SSHPublicKeyFile = "/private/key-location-marker.pub"
	c.VM.CustomDataFile = "/private/init-location-marker.sh"
	c.Tags["sensitive"] = "tag-value-marker"
	plan := BuildPlan(c)
	encoded, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{c.Auth.ClientSecretEnv, "secret-value-do-not-print", c.VM.SSHPublicKeyFile, c.VM.CustomDataFile, "tag-value-marker", "ssh-ed25519", "customData"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("plan leaks private field %q", forbidden)
		}
	}
	if plan.Mode != "offline_no_azure_calls" || plan.PublicIP || plan.DiskDeleteOption != "Detach" || !plan.InitializationConfigured {
		t.Fatalf("unsafe plan: %+v", plan)
	}
	if len(plan.Warnings) == 0 || len(plan.DataDisks) != 2 || plan.DataDisks[0].LUN == nil || *plan.DataDisks[0].LUN != 0 || *plan.DataDisks[1].LUN != 3 {
		t.Fatalf("incomplete plan: %+v", plan)
	}
}
