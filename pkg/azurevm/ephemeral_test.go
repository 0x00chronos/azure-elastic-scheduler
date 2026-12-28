package azurevm

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
)

func TestEphemeralPayloadAndPlan(t *testing.T) {
	c := testConfig()
	c.VM.OSDisk.Ephemeral = true
	c.VM.OSDisk.Placement = "ResourceDisk"
	c.VM.OSDisk.SKU = ""
	vm := BuildVM(c, testMaterial(t), "/nic", strings.Repeat("a", 32))
	os := vm.Properties.StorageProfile.OSDisk
	if os.DiffDiskSettings == nil || *os.DiffDiskSettings.Option != armcompute.DiffDiskOptionsLocal ||
		*os.DiffDiskSettings.Placement != armcompute.DiffDiskPlacementResourceDisk ||
		*os.Caching != armcompute.CachingTypesReadOnly || os.DeleteOption != nil || os.ManagedDisk != nil {
		t.Fatalf("invalid ephemeral request: %+v", os)
	}
	p := BuildPlan(c)
	if !p.OSDisk.Ephemeral || p.OSDisk.Placement != "ResourceDisk" || !strings.Contains(strings.Join(p.Warnings, " "), "nonpersistent") {
		t.Fatalf("ephemeral mode missing from plan: %+v", p)
	}
	c.VM.OSDisk.Ephemeral = false
	c.VM.OSDisk.Placement = ""
	c.VM.OSDisk.SKU = "Premium_LRS"
	managed := BuildVM(c, testMaterial(t), "/nic", strings.Repeat("a", 32)).Properties.StorageProfile.OSDisk
	if managed.DiffDiskSettings != nil || *managed.Caching != armcompute.CachingTypesReadWrite || *managed.DeleteOption != armcompute.DiskDeleteOptionTypesDetach {
		t.Fatalf("managed disk behavior changed: %+v", managed)
	}
}

func TestEphemeralSKUCapacity(t *testing.T) {
	c := testConfig()
	c.VM.OSDisk.Ephemeral = true
	c.VM.OSDisk.SizeGiB = 64
	sku := armcompute.ResourceSKU{Capabilities: []*armcompute.ResourceSKUCapabilities{
		{Name: to.Ptr("EphemeralOSDiskSupported"), Value: to.Ptr("True")},
		{Name: to.Ptr("MaxResourceVolumeMB"), Value: to.Ptr("65536")},
		{Name: to.Ptr("CachedDiskBytes"), Value: to.Ptr("34359738368")},
		{Name: to.Ptr("NvmeDiskSizeInMiB"), Value: to.Ptr("131072")},
	}}
	for _, tt := range []struct {
		p    string
		size int32
		ok   bool
	}{{"ResourceDisk", 64, true}, {"ResourceDisk", 65, false}, {"NvmeDisk", 128, true}, {"CacheDisk", 64, false}, {"CacheDisk", 32, true}, {"", 128, true}, {"", 129, false}} {
		c.VM.OSDisk.Placement, c.VM.OSDisk.SizeGiB = tt.p, tt.size
		if err := validateEphemeralSKU(c, sku); (err == nil) != tt.ok {
			t.Fatalf("%+v error=%v", tt, err)
		}
	}
	sku.Capabilities[0].Value = to.Ptr("False")
	if validateEphemeralSKU(c, sku) == nil {
		t.Fatal("unsupported SKU accepted")
	}
}

func ephemeralWorld(t *testing.T, data bool) *scaleWorld {
	t.Helper()
	w := newScaleWorld(t, 1)
	storage := objectProps(w.vm(1))["storageProfile"].(map[string]any)
	os := storage["osDisk"].(map[string]any)
	delete(w.resources, strings.ToLower(os["managedDisk"].(map[string]any)["id"].(string)))
	delete(os["managedDisk"].(map[string]any), "id")
	delete(os, "deleteOption")
	os["diffDiskSettings"] = map[string]any{"option": "Local", "placement": "ResourceDisk"}
	os["caching"] = "ReadOnly"
	if !data {
		for _, d := range storage["dataDisks"].([]any) {
			id := d.(map[string]any)["managedDisk"].(map[string]any)["id"].(string)
			delete(w.resources, strings.ToLower(id))
		}
		storage["dataDisks"] = []any{}
	}
	return w
}

func TestEphemeralDestroyOnlyVMAndActualManagedAssets(t *testing.T) {
	for _, data := range []bool{true, false} {
		w := ephemeralWorld(t, data)
		c := shrinkConfig(0)
		p := mustScalePlan(t, w, c, config.Material{})
		expectedDisks := 0
		if data {
			expectedDisks = 2
		}
		if len(p.Delete) != 1 || !p.Delete[0].EphemeralOSDisk || len(p.Delete[0].Disks) != expectedDisks || len(p.Delete[0].NICs) != 1 {
			t.Fatalf("bad plan: %+v", p)
		}
		result, err := w.service.ExecuteScale(context.Background(), c, config.Material{}, p, scaleApprove(p))
		if err != nil || !result.Complete || len(w.resources) != 0 {
			t.Fatalf("cleanup failed: %+v %v", result, err)
		}
		if len(w.mutations()) != 2+expectedDisks {
			t.Fatalf("unexpected deletion count: %d", len(w.mutations()))
		}
		for _, r := range w.requests {
			if strings.Contains(r.path, "/disks/workers-001-os-") {
				t.Fatal("must never query or delete local ephemeral disk as managed asset")
			}
		}
	}
}

func TestEphemeralDestroyRejectsManagedIDOrUnknownMode(t *testing.T) {
	for _, mode := range []string{"managedID", "unknown", "detach"} {
		w := ephemeralWorld(t, true)
		os := objectProps(w.vm(1))["storageProfile"].(map[string]any)["osDisk"].(map[string]any)
		switch mode {
		case "managedID":
			os["managedDisk"].(map[string]any)["id"] = "/foreign/disk"
		case "unknown":
			os["diffDiskSettings"].(map[string]any)["option"] = "Other"
		case "detach":
			os["deleteOption"] = "Detach"
		}
		if _, err := w.service.PlanScale(context.Background(), shrinkConfig(0), config.Material{}); err == nil || len(w.mutations()) != 0 {
			t.Fatalf("ambiguous storage accepted: %s", mode)
		}
	}
}

func TestCheckEphemeralSKUReadsAzureBeforeCreation(t *testing.T) {
	c := testConfig()
	c.VM.OSDisk.Ephemeral = true
	c.VM.OSDisk.Placement = "ResourceDisk"
	sku := map[string]any{"name": c.VM.Size, "resourceType": "virtualMachines", "locations": []string{c.Azure.Location}, "capabilities": []map[string]string{{"name": "EphemeralOSDiskSupported", "value": "True"}, {"name": "MaxResourceVolumeMB", "value": "65536"}}}
	b, _ := json.Marshal(map[string]any{"value": []any{sku}})
	w := newScaleWorld(t, 0)
	w.hook = func(r *http.Request, n int) (*http.Response, error, bool) {
		if r.Method == "GET" && strings.HasSuffix(strings.ToLower(r.URL.Path), "/skus") {
			return jsonResponse(r, 200, string(b)), nil, true
		}
		return nil, nil, false
	}
	if err := w.service.checkEphemeralSKU(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	c.VM.OSDisk.SizeGiB = 128
	if err := w.service.checkEphemeralSKU(context.Background(), c); err == nil {
		t.Fatal("oversized OS accepted")
	}
	if len(w.mutations()) != 0 {
		t.Fatal("SKU check mutated resources")
	}
}

func TestCreateEphemeralChecksSKUAndSendsLocalOS(t *testing.T) {
	c := testConfig()
	c.VM.OSDisk.Ephemeral = true
	c.VM.OSDisk.Placement = "ResourceDisk"
	for _, supported := range []bool{false, true} {
		sku := map[string]any{"name": c.VM.Size, "resourceType": "virtualMachines", "locations": []string{c.Azure.Location},
			"capabilities": []map[string]string{{"name": "EphemeralOSDiskSupported", "value": map[bool]string{true: "True", false: "False"}[supported]}, {"name": "MaxResourceVolumeMB", "value": "65536"}}}
		steps := createSteps()
		all := append([]restStep{}, steps[:2]...)
		all = append(all, restStep{method: "GET", path: "/skus", code: 200, body: jsonBody(map[string]any{"value": []any{sku}})})
		if supported {
			all = append(all, steps[2:]...)
		}
		service, records := mockedService(t, all)
		r, err := service.Create(context.Background(), c, testMaterial(t))
		if !supported {
			if err == nil || len(*records) != 3 {
				t.Fatalf("unsupported SKU must fail before NIC: %v", err)
			}
			continue
		}
		if err != nil || r.Stage != "arm_succeeded" || len(*records) != 6 {
			t.Fatalf("create failed: %+v %v", r, err)
		}
		var vm armcompute.VirtualMachine
		if err := json.Unmarshal((*records)[5].body, &vm); err != nil {
			t.Fatal(err)
		}
		os := vm.Properties.StorageProfile.OSDisk
		if os.DiffDiskSettings == nil || *os.DiffDiskSettings.Option != armcompute.DiffDiskOptionsLocal || os.DeleteOption != nil || *os.Caching != armcompute.CachingTypesReadOnly {
			t.Fatalf("wrong payload: %+v", os)
		}
	}
}
