package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/azurevm"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
)

// Build real SDK-shaped VM/NIC fixtures with ARM's read-only identity fields.
// All HTTP requests still go through readOnlyDeps and its non-GET rejection gate.
func dryShrinkObject(t *testing.T, value any) map[string]any {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err = json.Unmarshal(data, &object); err != nil {
		t.Fatal(err)
	}
	return object
}
func dryShrinkJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
func dryShrinkFixture(t *testing.T, file string) (map[string]any, func(*http.Request) *http.Response) {
	t.Helper()
	c, err := config.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	c.VM.Name = "workers-001"
	c.VM.Size = "Standard_D2s_v5"
	c.VM.AdminUsername = "azureuser"
	c.VM.OSDisk = config.Disk{SizeGiB: 64, SKU: "Premium_LRS"}
	c.VM.DataDisks = []config.DataDisk{{LUN: 0, SizeGiB: 128, SKU: "StandardSSD_LRS"}}
	c.Network.SubnetID = "/subscriptions/" + c.Azure.SubscriptionID + "/resourceGroups/rg-network/providers/Microsoft.Network/virtualNetworks/workers/subnets/private"
	prefix := "/subscriptions/" + c.Azure.SubscriptionID + "/resourceGroups/" + c.Azure.ResourceGroup + "/providers/"
	operation := strings.Repeat("a", 32)
	vmID := prefix + "Microsoft.Compute/virtualMachines/" + c.VM.Name
	nicName := c.VM.Name + "-nic-" + operation
	nicID := prefix + "Microsoft.Network/networkInterfaces/" + nicName
	vm := dryShrinkObject(t, azurevm.BuildVM(c, config.Material{}, nicID, operation))
	vm["name"] = c.VM.Name
	vm["id"] = vmID
	properties := vm["properties"].(map[string]any)
	properties["vmId"] = "10000000-0000-4000-8000-000000000001"
	properties["provisioningState"] = "Succeeded"
	storage := properties["storageProfile"].(map[string]any)
	refs := []map[string]any{storage["osDisk"].(map[string]any), storage["dataDisks"].([]any)[0].(map[string]any)}
	resources := map[string]map[string]any{strings.ToLower(vmID): vm}
	diskUUIDs := []string{"20000000-0000-4000-8000-000000000001", "20000000-0000-4000-8000-000000000002"}
	for i, ref := range refs {
		name := ref["name"].(string)
		id := prefix + "Microsoft.Compute/disks/" + name
		ref["managedDisk"].(map[string]any)["id"] = id
		resources[strings.ToLower(id)] = map[string]any{"name": name, "id": id, "managedBy": vmID, "properties": map[string]any{"uniqueId": diskUUIDs[i], "provisioningState": "Succeeded", "diskState": "Attached"}}
	}
	nic := dryShrinkObject(t, azurevm.BuildNIC(c, operation))
	nic["name"] = nicName
	nic["id"] = nicID
	np := nic["properties"].(map[string]any)
	np["resourceGuid"] = "30000000-0000-4000-8000-000000000001"
	np["provisioningState"] = "Succeeded"
	np["virtualMachine"] = map[string]any{"id": vmID}
	resources[strings.ToLower(nicID)] = nic
	return vm, func(r *http.Request) *http.Response {
		if strings.HasSuffix(strings.ToLower(r.URL.Path), "/virtualmachines") {
			return dryResponse(r, 200, dryShrinkJSON(t, map[string]any{"value": []any{vm}}))
		}
		if resource, ok := resources[strings.ToLower(r.URL.Path)]; ok {
			return dryResponse(r, 200, dryShrinkJSON(t, resource))
		}
		t.Fatalf("unexpected shrink dry-run read: %s", r.URL.Path)
		return dryResponse(r, 404, `{"error":{"code":"ResourceNotFound"}}`)
	}
}
func assertDryShrinkRequests(t *testing.T, calls []string) {
	t.Helper()
	if len(calls) < 5 {
		t.Fatalf("expected inventory, VM, OS disk, data disk and NIC reads; got %v", calls)
	}
	for _, call := range calls {
		if !strings.HasPrefix(call, "GET ") {
			t.Fatalf("dry-run issued non-read method: %s", call)
		}
	}
}

func TestShrinkDryRunAndReviewedApplyRequireNoDestructiveApprovalsOrState(t *testing.T) {
	file := scaleConfigFile(t)
	_, respond := dryShrinkFixture(t, file)
	calls := []string{}
	deps := readOnlyDeps(t, &calls, respond)
	root := t.TempDir()
	state := filepath.Join(root, "state-must-not-exist")
	planFile := filepath.Join(root, "reviewed.json")
	var out, logs bytes.Buffer
	args := []string{"scale", "--config", file, "--dry-run", "--state-dir", state, "--log-level", "debug", "--log-format", "json"}
	// No --yes, --confirm-delete, --ack-no-drain or --ack-single-writer.
	if err := runWithDependencies(context.Background(), args, &out, &logs, deps); err != nil {
		t.Fatal(err)
	}
	result := decodeResult(t, &out)
	deletions, ok := result["delete_highest_slot_first"].([]any)
	if !ok || len(deletions) != 1 || result["desired_count"] != float64(0) {
		t.Fatalf("dry-run did not describe 1->0 shrink: %#v", result)
	}
	target := deletions[0].(map[string]any)
	if len(target["disks"].([]any)) != 2 || len(target["nics"].([]any)) != 1 {
		t.Fatal("dry-run omitted linked assets")
	}
	assertDryShrinkRequests(t, calls)
	assertNoPath(t, state)
	assertNoPath(t, planFile)
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("preview created files: %v %v", entries, err)
	}
	// The explicit --plan-out is the only permitted file write.
	out.Reset()
	logs.Reset()
	calls = nil
	if err := runWithDependencies(context.Background(), append(append([]string{}, args...), "--plan-out", planFile), &out, &logs, deps); err != nil {
		t.Fatal(err)
	}
	reviewed, err := loadScalePlan(planFile)
	if err != nil || len(reviewed.Delete) != 1 || len(reviewed.Create) != 0 {
		t.Fatalf("wrong saved manifest: %+v %v", reviewed, err)
	}
	before, err := os.ReadFile(planFile)
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	logs.Reset()
	calls = nil
	if err := runWithDependencies(context.Background(), append(append([]string{}, args...), "--apply-plan", planFile), &out, &logs, deps); err != nil {
		t.Fatal(err)
	}
	result = decodeResult(t, &out)
	if result["dry_run"] != true || result["manifest_matches"] != true {
		t.Fatalf("review-only apply result: %#v", result)
	}
	assertDryShrinkRequests(t, calls)
	assertNoPath(t, state)
	after, err := os.ReadFile(planFile)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("review-only apply modified saved manifest")
	}
	entries, err = os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != "reviewed.json" {
		t.Fatalf("dry-run created lock/journal artifacts: %v %v", entries, err)
	}
	if strings.Contains(logs.String(), "TOKEN_SENTINEL") {
		t.Fatal("debug logging leaked credential")
	}
}

func TestShrinkApplyPlanDryRunRejectsVMReplacementWithoutWrites(t *testing.T) {
	file := scaleConfigFile(t)
	vm, respond := dryShrinkFixture(t, file)
	calls := []string{}
	deps := readOnlyDeps(t, &calls, respond)
	root := t.TempDir()
	state := filepath.Join(root, "state-must-not-exist")
	planFile := filepath.Join(root, "reviewed.json")
	args := []string{"scale", "--config", file, "--dry-run", "--state-dir", state, "--log-level", "debug", "--log-format", "json"}
	var out, logs bytes.Buffer
	if err := runWithDependencies(context.Background(), append(append([]string{}, args...), "--plan-out", planFile), &out, &logs, deps); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(planFile)
	if err != nil {
		t.Fatal(err)
	}
	vm["properties"].(map[string]any)["vmId"] = "99999999-9999-4999-8999-999999999999"
	out.Reset()
	logs.Reset()
	calls = nil
	err = runWithDependencies(context.Background(), append(append([]string{}, args...), "--apply-plan", planFile), &out, &logs, deps)
	if err == nil || !strings.Contains(err.Error(), "changed since planning") || out.Len() != 0 {
		t.Fatalf("replaced VM accepted: %v %s", err, out.String())
	}
	assertDryShrinkRequests(t, calls)
	assertNoPath(t, state)
	after, readErr := os.ReadFile(planFile)
	if readErr != nil || !bytes.Equal(before, after) {
		t.Fatal("drift check rewrote reviewed plan")
	}
	entries, readErr := os.ReadDir(root)
	if readErr != nil || len(entries) != 1 || entries[0].Name() != "reviewed.json" {
		t.Fatalf("drift check created mutation state: %v %v", entries, readErr)
	}
	if strings.Contains(logs.String(), "TOKEN_SENTINEL") {
		t.Fatal("debug logging leaked credential")
	}
}
