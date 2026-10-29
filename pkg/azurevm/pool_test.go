package azurevm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"testing"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
)

func poolConfig(count int) config.Config {
	c := testConfig()
	c.Pool = &config.Pool{Name: "workers", Count: to.Ptr(count)}
	return c
}
func poolVMID(name string) string { c := testConfig(); c.VM.Name = name; return vmID(c) }
func poolVM(name, pool, power, provisioning string) map[string]any {
	vm := map[string]any{
		"id": poolVMID(name), "name": name,
		"tags":       map[string]any{"aes-managed-by": "azure-elastic-scheduler", "aes-pool": pool, "aes-slot": name},
		"properties": map[string]any{"provisioningState": provisioning},
	}
	if power != "" {
		vm["properties"].(map[string]any)["instanceView"] = map[string]any{"statuses": []any{map[string]any{"code": "PowerState/" + power}}}
	}
	return vm
}
func jsonBody(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
func poolCreateSteps(slot string) []restStep {
	steps := createSteps()
	steps[0].path = "/virtualMachines/" + slot
	steps[2].path = "/networkInterfaces/" + slot + "-nic-"
	steps[3].path = steps[2].path
	steps[4].path = "/virtualMachines/" + slot
	return steps
}
func poolMissingStep(slot string) restStep {
	return restStep{method: "GET", path: "/virtualMachines/" + slot, code: 404, body: notFound}
}
func assertPoolTags(t *testing.T, record requestRecord, pool, slot string) {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(record.body, &body); err != nil {
		t.Fatal(err)
	}
	tags := body["tags"].(map[string]any)
	if tags["aes-managed-by"] != "azure-elastic-scheduler" || tags["aes-pool"] != pool || tags["aes-slot"] != slot || tags["aes-vm"] != slot {
		t.Fatalf("unsafe pool tags: %#v", tags)
	}
	if tags["aes-operation"] == "" {
		t.Fatal("missing operation ownership")
	}
}

func TestCreatePoolPreflightsAllSlotsThenFillsOnlyMissing(t *testing.T) {
	c := poolConfig(2)
	steps := []restStep{
		poolMissingStep("workers-001"),
		{method: "GET", path: "/virtualMachines/workers-002", code: 200, body: jsonBody(poolVM("workers-002", "workers", "deallocated", "Succeeded"))},
	}
	steps = append(steps, poolCreateSteps("workers-001")...)
	service, records := mockedService(t, steps)
	var progress []PoolSlotResult
	result, err := service.CreatePool(context.Background(), c, testMaterial(t), func(slot PoolSlotResult) { progress = append(progress, slot) })
	if err != nil {
		t.Fatal(err)
	}
	if !result.Complete || result.Created != 1 || result.Existing != 1 || result.Failed != 0 || result.NotAttempted != 0 || len(result.Instances) != 2 {
		t.Fatalf("unexpected result: %+v", result)
	}
	if result.Instances[0].Name != "workers-001" || result.Instances[0].Outcome != "created" || result.Instances[1].Outcome != "existing_not_modified" {
		t.Fatalf("unexpected slots: %+v", result.Instances)
	}
	if len(*records) != 7 {
		t.Fatalf("got %d calls", len(*records))
	}
	for _, record := range (*records)[:2] {
		if record.method != "GET" {
			t.Fatal("writes started before preflight finished")
		}
	}
	for _, record := range *records {
		if record.method == "POST" {
			t.Fatal("create-pool must not start existing workers")
		}
		if record.method == "PUT" {
			assertPoolTags(t, record, "workers", "workers-001")
		}
	}
	if (*records)[6].header.Get("If-None-Match") != "*" {
		t.Fatal("pool VM create lacks atomic create-only precondition")
	}
	if len(progress) != 2 || progress[0].Outcome != "existing_not_modified" || progress[1].Outcome != "created" {
		t.Fatalf("unexpected progress: %+v", progress)
	}
	assertNoDelete(t, *records)
}

func TestCreatePoolExistingMembersAreIdempotentAndSmallerCountDoesNotRemoveExtras(t *testing.T) {
	// Only desired slot 001 is queried. Previously-created slot 002 is untouched.
	c := poolConfig(1)
	service, records := mockedService(t, []restStep{{method: "GET", path: "/virtualMachines/workers-001", code: 200, body: jsonBody(poolVM("workers-001", "workers", "stopped", "Failed"))}})
	result, err := service.CreatePool(context.Background(), c, testMaterial(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Complete || result.Existing != 1 || result.Created != 0 || len(*records) != 1 {
		t.Fatalf("unexpected result %+v", result)
	}
	if result.Instances[0].Create != nil {
		t.Fatal("existing VM must not be recreated even if stopped or failed")
	}
}

func TestCreatePoolOwnershipConflictsAbortBeforeAllMutations(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(map[string]any)
	}{
		{"untagged", func(vm map[string]any) { delete(vm, "tags") }},
		{"another pool", func(vm map[string]any) { vm["tags"].(map[string]any)["aes-pool"] = "foreign" }},
		{"another tool", func(vm map[string]any) { vm["tags"].(map[string]any)["aes-managed-by"] = "terraform" }},
		{"case differs", func(vm map[string]any) { vm["tags"].(map[string]any)["aes-managed-by"] = "Azure-Elastic-Scheduler" }},
		{"wrong slot", func(vm map[string]any) { vm["tags"].(map[string]any)["aes-slot"] = "workers-999" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			existing := poolVM("workers-002", "workers", "running", "Succeeded")
			tc.change(existing)
			service, records := mockedService(t, []restStep{poolMissingStep("workers-001"), {method: "GET", path: "/virtualMachines/workers-002", code: 200, body: jsonBody(existing)}})
			result, err := service.CreatePool(context.Background(), poolConfig(3), testMaterial(t), nil)
			if err == nil || !strings.Contains(err.Error(), "ownership conflict") {
				t.Fatalf("unexpected error: %v", err)
			}
			if result.Complete || result.Failed != 1 || result.NotAttempted != 2 || result.Created != 0 {
				t.Fatalf("unsafe summary: %+v", result)
			}
			for _, record := range *records {
				if record.method != "GET" {
					t.Fatal("ownership conflict must not mutate")
				}
			}
		})
	}
}

func TestCreatePoolPreflightAuthorizationErrorIsNotAbsence(t *testing.T) {
	service, records := mockedService(t, []restStep{poolMissingStep("workers-001"), {method: "GET", path: "/virtualMachines/workers-002", code: 403, body: `{"error":{"code":"AuthorizationFailed","message":"SECRET"}}`}})
	result, err := service.CreatePool(context.Background(), poolConfig(2), testMaterial(t), nil)
	if err == nil || strings.Contains(err.Error(), "SECRET") || result.Created != 0 || result.Failed != 1 {
		t.Fatalf("unsafe error/result: %v %+v", err, result)
	}
	for _, record := range *records {
		if record.method != "GET" {
			t.Fatal("403 preflight must not cause writes")
		}
	}
}

func TestCreatePoolStopsAfterFirstCreationFailureAndPreservesRecovery(t *testing.T) {
	steps := []restStep{poolMissingStep("workers-001"), poolMissingStep("workers-002"), poolMissingStep("workers-003")}
	steps = append(steps, poolCreateSteps("workers-001")...)
	failure := poolCreateSteps("workers-002")[:4]
	failure[3].respond = nil
	failure[3].code = 400
	failure[3].body = `{"error":{"code":"InvalidResource","message":"SECRET"}}`
	steps = append(steps, failure...)
	service, records := mockedService(t, steps)
	result, err := service.CreatePool(context.Background(), poolConfig(3), testMaterial(t), nil)
	if err == nil || result.Complete || result.Created != 1 || result.Failed != 1 || result.NotAttempted != 1 {
		t.Fatalf("unexpected result/error: %+v %v", result, err)
	}
	failed := result.Instances[1]
	if failed.Create == nil || failed.Create.NICID == "" || failed.Create.OperationID == "" || failed.Create.Recovery == "" || failed.Outcome != "failed" {
		t.Fatalf("recovery record lost: %+v", failed)
	}
	if result.Instances[2].Create != nil || result.Instances[2].Outcome != "not_attempted" {
		t.Fatal("later slot must remain unattempted")
	}
	encoded := jsonBody(result)
	if strings.Contains(encoded, "SECRET") {
		t.Fatal("pool result exposes raw SDK message")
	}
	assertNoDelete(t, *records)
}

func TestCreatePoolSecondExistenceCheckPreventsConcurrentAdoption(t *testing.T) {
	service, records := mockedService(t, []restStep{poolMissingStep("workers-001"), {method: "GET", path: "/virtualMachines/workers-001", code: 200, body: jsonBody(poolVM("workers-001", "workers", "running", "Succeeded"))}})
	result, err := service.CreatePool(context.Background(), poolConfig(1), testMaterial(t), nil)
	if err == nil || result.Failed != 1 || result.Created != 0 || result.Instances[0].Create == nil {
		t.Fatalf("concurrent create not rejected: %+v %v", result, err)
	}
	for _, record := range *records {
		if record.method != "GET" {
			t.Fatal("newly-existing VM must not be adopted or updated")
		}
	}
}

func TestPoolSlotBoundariesDefaultsAndTags(t *testing.T) {
	c := poolConfig(100)
	c.Pool.Name = strings.Repeat("w", 53)
	slot := slotConfig(c, 100)
	if len(slot.VM.Name) != 57 || !strings.HasSuffix(slot.VM.Name, "-100") {
		t.Fatalf("invalid boundary slot name %q", slot.VM.Name)
	}
	vm := BuildVM(slot, testMaterial(t), "/nic", strings.Repeat("a", 32))
	if len(*vm.Properties.StorageProfile.OSDisk.Name) > 80 {
		t.Fatal("pool OS disk name too long")
	}
	for _, disk := range vm.Properties.StorageProfile.DataDisks {
		if len(*disk.Name) > 80 {
			t.Fatal("pool data disk name too long")
		}
	}
	if len(resourceName(slot.VM.Name, "nic", strings.Repeat("a", 32))) > 80 {
		t.Fatal("pool NIC name too long")
	}
	if stringValue(vm.Tags["aes-pool"]) != c.Pool.Name || stringValue(vm.Tags["aes-slot"]) != slot.VM.Name {
		t.Fatal("pool names not retained in tags")
	}
	c = poolConfig(1)
	c.Pool = &config.Pool{}
	if c.PoolCount() != 1 || c.PoolName() != c.VM.Name || c.SlotName(1) != "worker-001" {
		t.Fatal("pool omitted fields do not fall back correctly")
	}
	c.Tags = map[string]string{}
	for i := 0; i < 45; i++ {
		c.Tags[fmt.Sprintf("tag%d", i)] = "value"
	}
	if err := c.ValidateCreate(); err != nil {
		t.Fatalf("45 tags should fit: %v", err)
	}
	if got := len(tags(slotConfig(c, 1), "operation")); got != 50 {
		t.Fatalf("want 50 tags, got %d", got)
	}
	c.Tags["extra"] = "value"
	if err := c.ValidateCreate(); err == nil {
		t.Fatal("pool must reserve 5 tags")
	}
}

func TestInvalidPoolAndSingleVMMethodsMakeNoRESTCalls(t *testing.T) {
	for _, count := range []int{0, -1, 101} {
		t.Run(fmt.Sprintf("count%d", count), func(t *testing.T) {
			service, records := mockedService(t, nil)
			c := poolConfig(count)
			if _, err := service.CreatePool(context.Background(), c, testMaterial(t), nil); err == nil {
				t.Fatal("invalid pool count accepted")
			}
			if count != 0 {
				if _, err := service.PoolStatus(context.Background(), c); err == nil {
					t.Fatal("invalid status pool count accepted")
				}
			}
			if len(*records) != 0 {
				t.Fatal("invalid pool queried Azure")
			}
		})
	}
	service, records := mockedService(t, nil)
	c := poolConfig(1)
	if _, err := service.Create(context.Background(), c, testMaterial(t)); err == nil {
		t.Fatal("single Create accepted pool")
	}
	if _, err := service.Status(context.Background(), c); err == nil {
		t.Fatal("single Status accepted pool")
	}
	if err := service.Start(context.Background(), c); err == nil {
		t.Fatal("single Start accepted pool")
	}
	if err := service.Stop(context.Background(), c, false); err == nil {
		t.Fatal("single Stop accepted pool")
	}
	if len(*records) != 0 {
		t.Fatal("single methods must reject pool before Azure")
	}
}

func poolListStep(body string) restStep {
	return restStep{method: "GET", path: "/resourceGroups/rg-test/providers/Microsoft.Compute/virtualMachines", code: 200, body: body}
}
func poolGetStep(t *testing.T, vm map[string]any) restStep {
	t.Helper()
	name := vm["name"].(string)
	return restStep{method: "GET", path: "/virtualMachines/" + name, respond: func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("$expand") != "instanceView" {
			t.Fatal("pool status must request instanceView")
		}
		if path.Base(r.URL.Path) != name {
			t.Fatalf("incorrect status target %s", r.URL.Path)
		}
		return jsonResponse(r, 200, jsonBody(vm)), nil
	}}
}

func TestPoolStatusPaginatesFiltersDeduplicatesAndCountsAllMembers(t *testing.T) {
	running := poolVM("workers-001", "workers", "running", "Succeeded")
	deallocated := poolVM("workers-002", "workers", "deallocated", "Succeeded")
	stopped := poolVM("workers-050", "workers", "stopped", "Succeeded")
	failed := poolVM("workers-099", "workers", "", "Failed")
	foreignTool := poolVM("foreign-tool", "workers", "running", "Succeeded")
	foreignTool["tags"].(map[string]any)["aes-managed-by"] = "other-tool"
	foreignPool := poolVM("foreign-pool", "other", "running", "Succeeded")
	duplicate := poolVM("workers-001", "workers", "running", "Succeeded")
	duplicate["id"] = strings.ToUpper(poolVMID("workers-001"))
	first := map[string]any{"value": []any{stopped, foreignTool, running, foreignPool}, "nextLink": "https://management.azure.com/subscriptions/" + testSubscription + "/resourceGroups/rg-test/providers/Microsoft.Compute/virtualMachines?api-version=2024-11-01&$skiptoken=page2"}
	second := map[string]any{"value": []any{failed, deallocated, duplicate, nil}}
	steps := []restStep{poolListStep(jsonBody(first)), poolListStep(jsonBody(second)), poolGetStep(t, running), poolGetStep(t, deallocated), poolGetStep(t, stopped), poolGetStep(t, failed)}
	steps[1].respond = func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("$skiptoken") != "page2" {
			t.Fatalf("pager did not follow nextLink: %s", r.URL.RawQuery)
		}
		return jsonResponse(r, 200, jsonBody(second)), nil
	}
	service, records := mockedService(t, steps)
	c := poolConfig(1)
	c.VM.SSHPublicKeyFile = "/missing.pub"
	c.VM.CustomDataFile = "/missing.sh"
	result, err := service.PoolStatus(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if !result.ListComplete || result.Partial || result.Summary.Total == nil || *result.Summary.Total != 4 || result.Summary.KnownTotal != 4 {
		t.Fatalf("wrong inventory: %+v", result)
	}
	if result.Summary.Running != 1 || result.Summary.Deallocated != 1 || result.Summary.Stopped != 1 || result.Summary.Unknown != 1 || result.Summary.StatusErrors != 0 {
		t.Fatalf("wrong summary: %+v", result.Summary)
	}
	if result.Instances[3].ProvisioningState != "Failed" || result.Instances[3].InitStatus != "not_verified" {
		t.Fatal("failed provisioning or readiness semantics lost")
	}
	if len(*records) != 6 {
		t.Fatalf("duplicate/foreign records caused extra queries: %d", len(*records))
	}
	for i, instance := range result.Instances {
		if i > 0 && result.Instances[i-1].Name >= instance.Name {
			t.Fatal("instances must be sorted and deduplicated")
		}
	}
}

func TestPoolStatusPerInstanceErrorRemainsVisibleAndReturnsPartial(t *testing.T) {
	one, two := poolVM("workers-001", "workers", "running", "Succeeded"), poolVM("workers-002", "workers", "running", "Succeeded")
	service, _ := mockedService(t, []restStep{poolListStep(jsonBody(map[string]any{"value": []any{one, two}})), poolGetStep(t, one), {method: "GET", path: "/virtualMachines/workers-002", code: 403, body: `{"error":{"code":"AuthorizationFailed","message":"SECRET"}}`}})
	result, err := service.PoolStatus(context.Background(), poolConfig(1))
	if err == nil || !result.Partial || !result.ListComplete || result.Summary.Total == nil || *result.Summary.Total != 2 || result.Summary.Unknown != 1 || result.Summary.StatusErrors != 1 {
		t.Fatalf("incorrect partial result %+v %v", result, err)
	}
	if result.Instances[1].Error == "" || result.Instances[1].PowerState != "unknown" {
		t.Fatal("failed status entry was hidden")
	}
	if strings.Contains(jsonBody(result), "SECRET") || strings.Contains(err.Error(), "SECRET") {
		t.Fatal("raw Azure message leaked")
	}
}

func TestPoolStatusRechecksOwnershipAndRefusesOutOfScopeIDs(t *testing.T) {
	one := poolVM("workers-001", "workers", "running", "Succeeded")
	changed := poolVM("workers-001", "foreign", "running", "Succeeded")
	malformed := poolVM("workers-002", "workers", "running", "Succeeded")
	malformed["id"] = strings.Replace(poolVMID("workers-002"), "rg-test", "foreign-rg", 1)
	service, records := mockedService(t, []restStep{poolListStep(jsonBody(map[string]any{"value": []any{one, malformed}})), poolGetStep(t, changed)})
	result, err := service.PoolStatus(context.Background(), poolConfig(2))
	if err == nil || !result.Partial || result.ListComplete || result.Summary.Total != nil || result.Summary.KnownTotal != 1 || result.Summary.StatusErrors != 1 || result.Summary.Unknown != 1 {
		t.Fatalf("ownership changes not surfaced: %+v %v", result, err)
	}
	if len(*records) != 2 {
		t.Fatal("out-of-scope ID must never cause a query")
	}
	if len(result.Instances) != 1 || !strings.Contains(result.Instances[0].Error, "ownership changed") || len(result.Errors) != 1 || !strings.Contains(result.Errors[0], "out-of-scope") {
		t.Fatalf("unexpected errors: %+v", result.Instances)
	}
}

func TestPoolStatusListFailureKeepsKnownLowerBoundAndInstanceStatuses(t *testing.T) {
	one := poolVM("workers-001", "workers", "running", "Succeeded")
	first := map[string]any{"value": []any{one}, "nextLink": "https://management.azure.com/subscriptions/" + testSubscription + "/resourceGroups/rg-test/providers/Microsoft.Compute/virtualMachines?api-version=2024-11-01&$skiptoken=page2"}
	failure := poolListStep(`{"error":{"code":"AuthorizationFailed","message":"SECRET"}}`)
	failure.code = 403
	service, _ := mockedService(t, []restStep{poolListStep(jsonBody(first)), failure, poolGetStep(t, one)})
	result, err := service.PoolStatus(context.Background(), poolConfig(1))
	if err == nil || result.ListComplete || !result.Partial || result.Summary.Total != nil || result.Summary.KnownTotal != 1 || result.Summary.Running != 1 || len(result.Errors) != 1 {
		t.Fatalf("incomplete inventory misrepresented: %+v %v", result, err)
	}
	if strings.Contains(jsonBody(result), "SECRET") {
		t.Fatal("list response body leaked")
	}
}

func TestPoolStatusEmptyAndFirstPageFailureDiffer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		code     int
		body     string
		complete bool
	}{
		{"empty", 200, `{"value":[]}`, true},
		{"list failed", 403, `{"error":{"code":"AuthorizationFailed"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := poolListStep(tc.body)
			step.code = tc.code
			service, _ := mockedService(t, []restStep{step})
			result, err := service.PoolStatus(context.Background(), poolConfig(1))
			if (err == nil) != tc.complete || result.ListComplete != tc.complete || (result.Summary.Total != nil) != tc.complete || result.Summary.KnownTotal != 0 {
				t.Fatalf("empty vs unknown inventory conflated: %+v %v", result, err)
			}
		})
	}
}

func TestPoolContextErrorsRemainClassifiable(t *testing.T) {
	for _, sentinel := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			list := poolListStep("")
			list.respond = func(*http.Request) (*http.Response, error) { return nil, fmt.Errorf("SECRET wrapped %w", sentinel) }
			service, _ := mockedService(t, []restStep{list})
			result, err := service.PoolStatus(context.Background(), poolConfig(1))
			if !errors.Is(err, sentinel) || !result.Partial || result.ListComplete || strings.Contains(jsonBody(result), "SECRET") {
				t.Fatalf("context classification or sanitization lost: %+v %v", result, err)
			}
		})
	}
}
