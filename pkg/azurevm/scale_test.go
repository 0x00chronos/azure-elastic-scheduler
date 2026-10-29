package azurevm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

// scaleWorld is an in-memory ARM transport, not an Azure integration environment.
// Fixtures are real SDK create payloads augmented with ARM read-only identity fields.
type scaleWorld struct {
	t         *testing.T
	service   *Service
	resources map[string]map[string]any
	requests  []requestRecord
	calls     map[string]int
	paginated bool
	hook      func(*http.Request, int) (*http.Response, error, bool)
}

func asObject(t *testing.T, v any) map[string]any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err = json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
func objectProps(v map[string]any) map[string]any { return v["properties"].(map[string]any) }
func newScaleWorld(t *testing.T, count int) *scaleWorld {
	t.Helper()
	w := &scaleWorld{t: t, resources: map[string]map[string]any{}, calls: map[string]int{}}
	c := poolConfig(count)
	for slot := 1; slot <= count; slot++ {
		sc := slotConfig(c, slot)
		op := fmt.Sprintf("%032x", slot)
		id := vmID(sc)
		nicName := resourceName(sc.VM.Name, "nic", op)
		nicID := scaleResourceID(sc, "Microsoft.Network", "networkInterfaces", nicName)
		vm := asObject(t, BuildVM(sc, testMaterial(t), nicID, op))
		vm["id"] = id
		vm["name"] = sc.VM.Name
		props := objectProps(vm)
		props["vmId"] = fmt.Sprintf("10000000-0000-0000-0000-%012d", slot)
		props["provisioningState"] = "Succeeded"
		storage := props["storageProfile"].(map[string]any)
		disks := []map[string]any{storage["osDisk"].(map[string]any)}
		for _, disk := range storage["dataDisks"].([]any) {
			disks = append(disks, disk.(map[string]any))
		}
		for i, ref := range disks {
			name := ref["name"].(string)
			diskID := scaleResourceID(sc, "Microsoft.Compute", "disks", name)
			ref["managedDisk"].(map[string]any)["id"] = diskID
			disk := map[string]any{"id": diskID, "name": name, "managedBy": id, "properties": map[string]any{"uniqueId": fmt.Sprintf("20000000-0000-0000-%04d-%012d", i, slot), "provisioningState": "Succeeded", "diskState": "Attached"}}
			w.resources[strings.ToLower(diskID)] = disk
		}
		nic := asObject(t, BuildNIC(sc, op))
		nic["id"] = nicID
		nic["name"] = nicName
		np := objectProps(nic)
		np["resourceGuid"] = fmt.Sprintf("30000000-0000-0000-0000-%012d", slot)
		np["provisioningState"] = "Succeeded"
		np["virtualMachine"] = map[string]any{"id": id}
		w.resources[strings.ToLower(nicID)] = nic
		w.resources[strings.ToLower(id)] = vm
	}
	transport := transportFunc(w.do)
	var err error
	// Deliberately allow ordinary read retries. ExecuteScale must override DELETE retry.
	w.service, err = New(testSubscription, fakeCredential{}, &arm.ClientOptions{ClientOptions: azcore.ClientOptions{Transport: transport, Retry: policy.RetryOptions{MaxRetries: 2, RetryDelay: time.Millisecond, MaxRetryDelay: time.Millisecond}}})
	if err != nil {
		t.Fatal(err)
	}
	return w
}
func (w *scaleWorld) do(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	w.requests = append(w.requests, requestRecord{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: body})
	key := r.Method + " " + strings.ToLower(r.URL.Path)
	w.calls[key]++
	if w.hook != nil {
		if response, err, handled := w.hook(r, w.calls[key]); handled {
			return response, err
		}
	}
	resourceKey := strings.ToLower(r.URL.Path)
	if r.Method == "GET" && strings.HasSuffix(resourceKey, "/virtualmachines") {
		values := []any{}
		ids := []string{}
		for id := range w.resources {
			if strings.Contains(id, "/virtualmachines/") {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		for _, id := range ids {
			values = append(values, w.resources[id])
		}
		response := map[string]any{"value": values}
		if w.paginated && len(values) > 1 {
			half := len(values) / 2
			if r.URL.Query().Get("$skiptoken") == "page2" {
				response["value"] = values[half:]
			} else {
				response["value"] = values[:half]
				response["nextLink"] = "https://management.azure.com" + r.URL.Path + "?api-version=2024-11-01&$skiptoken=page2"
			}
		}
		return jsonResponse(r, 200, jsonBody(response)), nil
	}
	if r.Method == "GET" && strings.Contains(resourceKey, "/images/") {
		return jsonResponse(r, 200, managedImage), nil
	}
	switch r.Method {
	case "GET":
		if resource, ok := w.resources[resourceKey]; ok {
			return jsonResponse(r, 200, jsonBody(resource)), nil
		}
		return jsonResponse(r, 404, notFound), nil
	case "DELETE":
		if _, ok := w.resources[resourceKey]; !ok {
			return jsonResponse(r, 404, notFound), nil
		}
		delete(w.resources, resourceKey)
		if strings.Contains(resourceKey, "/virtualmachines/") {
			for _, resource := range w.resources {
				p := objectProps(resource)
				if managed, ok := resource["managedBy"].(string); ok && strings.EqualFold(managed, r.URL.Path) {
					delete(resource, "managedBy")
					p["diskState"] = "Unattached"
				}
				if vm, ok := p["virtualMachine"].(map[string]any); ok && strings.EqualFold(vm["id"].(string), r.URL.Path) {
					delete(p, "virtualMachine")
				}
			}
		}
		return jsonResponse(r, 204, ""), nil
	case "PUT":
		var resource map[string]any
		if err := json.Unmarshal(body, &resource); err != nil {
			w.t.Fatal(err)
		}
		resource["id"] = r.URL.Path
		resource["name"] = path.Base(r.URL.Path)
		objectProps(resource)["provisioningState"] = "Succeeded"
		w.resources[resourceKey] = resource
		return jsonResponse(r, 200, jsonBody(resource)), nil
	default:
		w.t.Fatalf("unexpected scale request %s %s", r.Method, r.URL.Path)
		return nil, errors.New("unexpected request")
	}
}
func (w *scaleWorld) vm(slot int) map[string]any {
	return w.resources[strings.ToLower(poolVMID(fmt.Sprintf("workers-%03d", slot)))]
}
func (w *scaleWorld) asset(slot int, kind string) map[string]any {
	c := poolConfig(1)
	name := resourceName(fmt.Sprintf("workers-%03d", slot), kind, fmt.Sprintf("%032x", slot))
	provider, typ := "Microsoft.Compute", "disks"
	if kind == "nic" {
		provider, typ = "Microsoft.Network", "networkInterfaces"
	}
	return w.resources[strings.ToLower(scaleResourceID(c, provider, typ, name))]
}
func (w *scaleWorld) mutations() []requestRecord {
	var result []requestRecord
	for _, r := range w.requests {
		if r.method != "GET" {
			result = append(result, r)
		}
	}
	return result
}
func scaleApprove(p ScalePlan) ScaleApplyOptions {
	return ScaleApplyOptions{Yes: true, ConfirmDelete: p.Digest, AcknowledgeNoDrain: true, AcknowledgeSingleWriter: true, Record: func(ScaleResult) error { return nil }}
}
func mustScalePlan(t *testing.T, w *scaleWorld, c config.Config, m config.Material) ScalePlan {
	t.Helper()
	p, err := w.service.PlanScale(context.Background(), c, m)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.ValidateDigest(); err != nil {
		t.Fatal(err)
	}
	return p
}
func shrinkConfig(count int) config.Config {
	c := poolConfig(count)
	c.Azure.Location = ""
	c.VM = config.VM{Name: "workers"}
	c.Network = config.Network{}
	c.Tags = nil
	return c
}

func TestPlanScaleIsReadOnlyPaginatedAndOrdersHighestSlotsFirst(t *testing.T) {
	w := newScaleWorld(t, 5)
	w.paginated = true
	c := shrinkConfig(3)
	p := mustScalePlan(t, w, c, config.Material{})
	if len(p.Keep) != 3 || len(p.Create) != 0 || len(p.Delete) != 2 || p.Delete[0].VM.Name != "workers-005" || p.Delete[1].VM.Name != "workers-004" {
		t.Fatalf("wrong manifest: %+v", p)
	}
	if len(w.mutations()) != 0 {
		t.Fatal("plan performed mutation")
	}
	for _, d := range p.Delete {
		if len(d.Disks) != 3 || len(d.NICs) != 1 || d.VM.UniqueID == "" {
			t.Fatalf("incomplete linked asset proof: %+v", d)
		}
	}
	again := mustScalePlan(t, w, c, config.Material{})
	if again.Digest != p.Digest {
		t.Fatal("unchanged snapshot must yield stable digest")
	}
}

func TestExecuteScaleFiveToThreeDeletesOnlyHighestVMsAndTheirAssets(t *testing.T) {
	w := newScaleWorld(t, 5)
	c := shrinkConfig(3)
	p := mustScalePlan(t, w, c, config.Material{})
	var snapshots []ScaleResult
	opts := scaleApprove(p)
	opts.Record = func(r ScaleResult) error {
		var clone ScaleResult
		_ = json.Unmarshal([]byte(jsonBody(r)), &clone)
		snapshots = append(snapshots, clone)
		return nil
	}
	result, err := w.service.ExecuteScale(context.Background(), c, config.Material{}, p, opts)
	if err != nil || !result.Complete || !result.MutationStarted || result.Recovery != "" {
		t.Fatalf("unexpected apply: %+v %v", result, err)
	}
	mutations := w.mutations()
	if len(mutations) != 10 || len(result.Steps) != 10 {
		t.Fatalf("want 2*(VM+OS+2data+NIC) deletes, got %d", len(mutations))
	}
	expected := []string{}
	for _, d := range p.Delete {
		expected = append(expected, d.VM.ID)
		for _, a := range d.Disks {
			expected = append(expected, a.ID)
		}
		for _, a := range d.NICs {
			expected = append(expected, a.ID)
		}
	}
	for i, r := range mutations {
		if r.method != "DELETE" || !strings.EqualFold(r.path, expected[i]) || result.Steps[i].State != "completed" {
			t.Fatalf("wrong delete order/step %d: %+v", i, r)
		}
	}
	for slot := 1; slot <= 3; slot++ {
		if w.vm(slot) == nil {
			t.Fatalf("retained slot %d was deleted", slot)
		}
	}
	for i, request := range w.requests {
		if request.method == "DELETE" && (i+1 >= len(w.requests) || w.requests[i+1].method != "GET" || w.requests[i+1].path != request.path) {
			t.Fatalf("DELETE not followed by absence verification: %s", request.path)
		}
	}
	if len(snapshots) < 21 {
		t.Fatal("recovery recorder not called before/after each mutation")
	}
}

func TestExecuteScaleThreeToFiveOnlyCreatesAndJournalsIDsBeforePUT(t *testing.T) {
	w := newScaleWorld(t, 3)
	c := poolConfig(5)
	m := testMaterial(t)
	p := mustScalePlan(t, w, c, m)
	if len(p.Delete) != 0 || strings.Join(p.Create, ",") != "workers-004,workers-005" {
		t.Fatalf("wrong growth plan: %+v", p)
	}
	var latest ScaleResult
	opts := scaleApprove(p)
	opts.Record = func(r ScaleResult) error { _ = json.Unmarshal([]byte(jsonBody(r)), &latest); return nil }
	w.hook = func(r *http.Request, _ int) (*http.Response, error, bool) {
		if r.Method == "PUT" {
			found := false
			for _, step := range latest.Steps {
				if step.Create != nil && step.Create.OperationID != "" && step.Create.NICID != "" && (strings.EqualFold(step.Create.NICID, r.URL.Path) || strings.EqualFold(step.Create.VMID, r.URL.Path)) {
					found = true
				}
			}
			if !found {
				t.Fatalf("PUT issued before durable IDs: %s", r.URL.Path)
			}
		}
		return nil, nil, false
	}
	result, err := w.service.ExecuteScale(context.Background(), c, m, p, opts)
	if err != nil || !result.Complete {
		t.Fatalf("growth failed: %+v %v", result, err)
	}
	mutations := w.mutations()
	if len(mutations) != 4 {
		t.Fatalf("want 2 NIC+VM PUT pairs, got %d", len(mutations))
	}
	for _, r := range mutations {
		if r.method != "PUT" {
			t.Fatal("growth issued non-PUT mutation")
		}
		if strings.Contains(r.path, "/virtualMachines/") && r.header.Get("If-None-Match") != "*" {
			t.Fatal("growth lost create-only condition")
		}
	}
}

func TestScaleZeroAndMinimalShrinkDoNotRequireCreateFilesOrMaterial(t *testing.T) {
	w := newScaleWorld(t, 1)
	c := shrinkConfig(0)
	p := mustScalePlan(t, w, c, config.Material{})
	if len(p.Delete) != 1 || len(p.Create) != 0 || len(p.Keep) != 0 {
		t.Fatalf("wrong zero plan: %+v", p)
	}
	result, err := w.service.ExecuteScale(context.Background(), c, config.Material{}, p, scaleApprove(p))
	if err != nil || !result.Complete {
		t.Fatalf("minimal shrink failed: %+v %v", result, err)
	}
	empty := newScaleWorld(t, 0)
	p = mustScalePlan(t, empty, c, config.Material{})
	result, err = empty.service.ExecuteScale(context.Background(), c, config.Material{}, p, scaleApprove(p))
	if err != nil || !result.Complete || result.MutationStarted || len(empty.mutations()) != 0 {
		t.Fatalf("empty zero pool not noop: %+v %v", result, err)
	}
}

func TestScaleMissingCreateMaterialHasTypedSentinel(t *testing.T) {
	w := newScaleWorld(t, 1)
	_, err := w.service.PlanScale(context.Background(), poolConfig(2), config.Material{})
	if !errors.Is(err, ErrScaleCreateMaterialRequired) || len(w.mutations()) != 0 {
		t.Fatalf("want material sentinel and no mutation, got %v", err)
	}
}

func TestScaleApprovalsAndManifestTamperingFailBeforeREST(t *testing.T) {
	w := newScaleWorld(t, 1)
	c := shrinkConfig(0)
	p := mustScalePlan(t, w, c, config.Material{})
	cases := []struct {
		name   string
		modify func(*ScalePlan, *ScaleApplyOptions)
	}{
		{"no yes", func(_ *ScalePlan, o *ScaleApplyOptions) { o.Yes = false }},
		{"no recorder", func(_ *ScalePlan, o *ScaleApplyOptions) { o.Record = nil }},
		{"no writer window", func(_ *ScalePlan, o *ScaleApplyOptions) { o.AcknowledgeSingleWriter = false }},
		{"wrong delete confirmation", func(_ *ScalePlan, o *ScaleApplyOptions) { o.ConfirmDelete = "wrong" }},
		{"no drain acknowledgment", func(_ *ScalePlan, o *ScaleApplyOptions) { o.AcknowledgeNoDrain = false }},
		{"tampered count", func(p *ScalePlan, _ *ScaleApplyOptions) { p.DesiredCount = 1 }},
		{"tampered VM identity", func(p *ScalePlan, _ *ScaleApplyOptions) { p.Delete[0].VM.UniqueID = "replacement" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var copy ScalePlan
			_ = json.Unmarshal([]byte(jsonBody(p)), &copy)
			opts := scaleApprove(copy)
			tc.modify(&copy, &opts)
			before := len(w.requests)
			_, err := w.service.ExecuteScale(context.Background(), c, config.Material{}, copy, opts)
			if err == nil || len(w.requests) != before {
				t.Fatalf("approval failure must precede REST: %v", err)
			}
		})
	}
}

func TestScalePlanningRejectsAmbiguousOrForeignOwnership(t *testing.T) {
	cases := []struct {
		name  string
		alter func(*scaleWorld)
	}{
		{"out of scope VM", func(w *scaleWorld) { w.vm(1)["id"] = strings.Replace(poolVMID("workers-001"), "rg-test", "foreign", 1) }},
		{"noncanonical slot", func(w *scaleWorld) { w.vm(1)["name"] = "workers-1"; w.vm(1)["id"] = poolVMID("workers-1") }},
		{"foreign owner", func(w *scaleWorld) { w.vm(1)["tags"].(map[string]any)["aes-managed-by"] = "terraform" }},
		{"case duplicate ownership tag", func(w *scaleWorld) { w.vm(1)["tags"].(map[string]any)["AES-POOL"] = "foreign" }},
		{"missing VM UUID", func(w *scaleWorld) { delete(objectProps(w.vm(1)), "vmId") }},
		{"missing disk UUID", func(w *scaleWorld) { delete(objectProps(w.asset(1, "os")), "uniqueId") }},
		{"missing NIC UUID", func(w *scaleWorld) { delete(objectProps(w.asset(1, "nic")), "resourceGuid") }},
		{"shared disk", func(w *scaleWorld) { objectProps(w.asset(1, "os"))["maxShares"] = 2 }},
		{"disk attached elsewhere", func(w *scaleWorld) { w.asset(1, "os")["managedBy"] = poolVMID("foreign") }},
		{"disk foreign tag", func(w *scaleWorld) {
			w.asset(1, "os")["tags"] = map[string]any{"AES-OPERATION": strings.Repeat("f", 32)}
		}},
		{"nonDetach OS", func(w *scaleWorld) {
			objectProps(w.vm(1))["storageProfile"].(map[string]any)["osDisk"].(map[string]any)["deleteOption"] = "Delete"
		}},
		{"foreign disk reference", func(w *scaleWorld) {
			objectProps(w.vm(1))["storageProfile"].(map[string]any)["osDisk"].(map[string]any)["managedDisk"].(map[string]any)["id"] = "/foreign/disk"
		}},
		{"public NIC association", func(w *scaleWorld) {
			objectProps(w.asset(1, "nic"))["ipConfigurations"].([]any)[0].(map[string]any)["properties"].(map[string]any)["publicIPAddress"] = map[string]any{"id": "/public"}
		}},
		{"foreign NIC ownership", func(w *scaleWorld) { w.asset(1, "nic")["tags"].(map[string]any)["aes-slot"] = "workers-002" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newScaleWorld(t, 1)
			tc.alter(w)
			_, err := w.service.PlanScale(context.Background(), shrinkConfig(0), config.Material{})
			if err == nil || len(w.mutations()) != 0 {
				t.Fatalf("unsafe plan accepted: %v", err)
			}
		})
	}
}

func TestScaleRebuildDetectsReplacedVMBeforeMutation(t *testing.T) {
	w := newScaleWorld(t, 1)
	c := shrinkConfig(0)
	p := mustScalePlan(t, w, c, config.Material{})
	objectProps(w.vm(1))["vmId"] = "99999999-9999-9999-9999-999999999999"
	result, err := w.service.ExecuteScale(context.Background(), c, config.Material{}, p, scaleApprove(p))
	if err == nil || result.MutationStarted || len(w.mutations()) != 0 {
		t.Fatalf("replacement accepted: %+v %v", result, err)
	}
}

func TestScaleFreshRecheckDetectsReplacementBeforeDelete(t *testing.T) {
	for _, kind := range []string{"vm", "os", "nic"} {
		t.Run(kind, func(t *testing.T) {
			w := newScaleWorld(t, 1)
			c := shrinkConfig(0)
			p := mustScalePlan(t, w, c, config.Material{})
			w.hook = func(r *http.Request, n int) (*http.Response, error, bool) {
				if r.Method == "GET" && n == 3 {
					switch kind {
					case "vm":
						if strings.HasSuffix(r.URL.Path, "/workers-001") {
							objectProps(w.vm(1))["vmId"] = "99999999-9999-9999-9999-999999999999"
						}
					case "os":
						if strings.Contains(r.URL.Path, "/disks/") && strings.Contains(path.Base(r.URL.Path), "-os-") {
							objectProps(w.asset(1, "os"))["uniqueId"] = "99999999-9999-9999-9999-999999999999"
						}
					case "nic":
						if strings.Contains(r.URL.Path, "/networkInterfaces/") {
							objectProps(w.asset(1, "nic"))["resourceGuid"] = "99999999-9999-9999-9999-999999999999"
						}
					}
				}
				return nil, nil, false
			}
			result, err := w.service.ExecuteScale(context.Background(), c, config.Material{}, p, scaleApprove(p))
			if err == nil || len(w.mutations()) != 0 || result.Recovery == "" {
				t.Fatalf("fresh replacement was not stopped: %+v %v", result, err)
			}
		})
	}
}

func TestScaleDetachedAssetReplacementOrReattachmentStopsCleanup(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		replace    bool
	}{{"disk replaced", "os", true}, {"disk reattached", "os", false}, {"NIC replaced", "nic", true}, {"NIC reattached", "nic", false}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newScaleWorld(t, 2)
			c := shrinkConfig(0)
			p := mustScalePlan(t, w, c, config.Material{})
			w.hook = func(r *http.Request, n int) (*http.Response, error, bool) {
				if r.Method == "GET" && n == 4 && strings.Contains(path.Base(r.URL.Path), "workers-002-"+tc.kind+"-") {
					asset := w.asset(2, tc.kind)
					if tc.replace {
						field := "uniqueId"
						if tc.kind == "nic" {
							field = "resourceGuid"
						}
						objectProps(asset)[field] = "99999999-9999-9999-9999-999999999999"
					} else if tc.kind == "nic" {
						objectProps(asset)["virtualMachine"] = map[string]any{"id": poolVMID("foreign")}
					} else {
						asset["managedBy"] = poolVMID("foreign")
						objectProps(asset)["diskState"] = "Attached"
					}
				}
				return nil, nil, false
			}
			result, err := w.service.ExecuteScale(context.Background(), c, config.Material{}, p, scaleApprove(p))
			if err == nil || result.Complete || result.Recovery == "" {
				t.Fatalf("replacement/attachment not stopped: %+v %v", result, err)
			}
			for _, r := range w.mutations() {
				if strings.HasSuffix(r.path, "/workers-001") || strings.Contains(r.path, "workers-001-") {
					t.Fatal("cleanup continued to next VM after asset identity changed")
				}
				if strings.Contains(path.Base(r.path), "workers-002-"+tc.kind+"-") {
					t.Fatal("changed asset was deleted")
				}
			}
		})
	}
}

func TestScaleDeleteTransportFailureNeverRetriesAndPreservesUnattempted(t *testing.T) {
	for _, cause := range []error{errors.New("SECRET network error"), context.DeadlineExceeded, context.Canceled} {
		t.Run(cause.Error(), func(t *testing.T) {
			w := newScaleWorld(t, 2)
			c := shrinkConfig(0)
			p := mustScalePlan(t, w, c, config.Material{})
			deletes := 0
			w.hook = func(r *http.Request, _ int) (*http.Response, error, bool) {
				if r.Method == "DELETE" {
					deletes++
					return nil, cause, true
				}
				return nil, nil, false
			}
			result, err := w.service.ExecuteScale(context.Background(), c, config.Material{}, p, scaleApprove(p))
			if err == nil || deletes != 1 || result.Complete || result.Recovery == "" || !result.MutationStarted {
				t.Fatalf("uncertain DELETE handling failed: deletes=%d %+v %v", deletes, result, err)
			}
			if result.Steps[0].State != "failed_or_uncertain" {
				t.Fatal("failed DELETE not marked uncertain")
			}
			for _, step := range result.Steps[1:] {
				if step.State != "not_attempted" {
					t.Fatal("later deletion was attempted")
				}
			}
			if strings.Contains(jsonBody(result), "SECRET") || strings.Contains(err.Error(), "SECRET") {
				t.Fatal("transport details leaked")
			}
			if errors.Is(cause, context.DeadlineExceeded) || errors.Is(cause, context.Canceled) {
				if !errors.Is(err, cause) {
					t.Fatal("context sentinel lost")
				}
			}
		})
	}
}

func TestScaleRecorderFailurePreventsMutations(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(fmt.Sprint(failAt), func(t *testing.T) {
			w := newScaleWorld(t, 1)
			c := shrinkConfig(0)
			p := mustScalePlan(t, w, c, config.Material{})
			n := 0
			opts := scaleApprove(p)
			opts.Record = func(ScaleResult) error {
				n++
				if n >= failAt {
					return errors.New("SECRET disk full")
				}
				return nil
			}
			result, err := w.service.ExecuteScale(context.Background(), c, config.Material{}, p, opts)
			if err == nil || len(w.mutations()) != 0 || strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("recorder failure allowed mutation: %+v %v", result, err)
			}
		})
	}
}

func TestScaleCreateIDRecorderFailurePreventsFirstPUT(t *testing.T) {
	w := newScaleWorld(t, 0)
	c := poolConfig(1)
	m := testMaterial(t)
	p := mustScalePlan(t, w, c, m)
	opts := scaleApprove(p)
	opts.Record = func(r ScaleResult) error {
		for _, step := range r.Steps {
			if step.Create != nil && step.Create.NICID != "" {
				return errors.New("journal unavailable")
			}
		}
		return nil
	}
	result, err := w.service.ExecuteScale(context.Background(), c, m, p, opts)
	if err == nil || len(w.mutations()) != 0 || result.Steps[0].Create == nil || result.Steps[0].Create.NICID == "" || result.Recovery == "" {
		t.Fatalf("create IDs were not protected before first PUT: %+v %v", result, err)
	}
}

func TestScaleAcceptedDeletePollingTimeoutStopsWithoutRetryOrAssetCleanup(t *testing.T) {
	w := newScaleWorld(t, 2)
	c := shrinkConfig(0)
	p := mustScalePlan(t, w, c, config.Material{})
	deletes := 0
	w.hook = func(r *http.Request, _ int) (*http.Response, error, bool) {
		if r.Method == "DELETE" {
			deletes++
			response := jsonResponse(r, 202, `{"status":"InProgress"}`)
			response.Header.Set("Azure-AsyncOperation", "https://management.azure.com/operations/scale-delete")
			return response, nil, true
		}
		if strings.HasPrefix(r.URL.Path, "/operations/") {
			return jsonResponse(r, 200, `{"status":"InProgress"}`), nil, true
		}
		return nil, nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	result, err := w.service.ExecuteScale(ctx, c, config.Material{}, p, scaleApprove(p))
	if !errors.Is(err, context.DeadlineExceeded) || deletes != 1 || result.Complete || result.Recovery == "" {
		t.Fatalf("polling timeout unsafe: deletes=%d %+v %v", deletes, result, err)
	}
	for _, step := range result.Steps[1:] {
		if step.State != "not_attempted" {
			t.Fatal("poll timeout did not stop remaining cleanup")
		}
	}
}

func TestScaleRejectsSharedReferencesAcrossRetainedVMs(t *testing.T) {
	w := newScaleWorld(t, 2)
	shared := objectProps(w.vm(1))["storageProfile"].(map[string]any)["osDisk"].(map[string]any)["managedDisk"].(map[string]any)["id"]
	objectProps(w.vm(2))["storageProfile"].(map[string]any)["dataDisks"].([]any)[0].(map[string]any)["managedDisk"].(map[string]any)["id"] = shared
	_, err := w.service.PlanScale(context.Background(), shrinkConfig(2), config.Material{})
	if err == nil || !strings.Contains(err.Error(), "shared across pool") || len(w.mutations()) != 0 {
		t.Fatalf("shared retained references accepted: %v", err)
	}
}

func TestScaleIncompleteInventoryAndMissingSlotRacesAbortReadOnly(t *testing.T) {
	t.Run("pagination failure", func(t *testing.T) {
		w := newScaleWorld(t, 2)
		w.paginated = true
		w.hook = func(r *http.Request, _ int) (*http.Response, error, bool) {
			if r.URL.Query().Get("$skiptoken") == "page2" {
				return jsonResponse(r, 403, `{"error":{"code":"AuthorizationFailed","message":"SECRET"}}`), nil, true
			}
			return nil, nil, false
		}
		_, err := w.service.PlanScale(context.Background(), shrinkConfig(0), config.Material{})
		if err == nil || strings.Contains(err.Error(), "SECRET") || len(w.mutations()) != 0 {
			t.Fatalf("incomplete inventory not rejected safely: %v", err)
		}
	})
	t.Run("desired slot appears after list", func(t *testing.T) {
		w := newScaleWorld(t, 1)
		w.hook = func(r *http.Request, _ int) (*http.Response, error, bool) {
			if strings.HasSuffix(r.URL.Path, "/virtualMachines") {
				return jsonResponse(r, 200, `{"value":[]}`), nil, true
			}
			return nil, nil, false
		}
		_, err := w.service.PlanScale(context.Background(), poolConfig(1), testMaterial(t))
		if err == nil || !strings.Contains(err.Error(), "appeared after inventory") || len(w.mutations()) != 0 {
			t.Fatalf("inventory race not rejected: %v", err)
		}
	})
}

func TestScaleVerifiesVMAbsenceBeforeAnyAssetCleanup(t *testing.T) {
	w := newScaleWorld(t, 1)
	c := shrinkConfig(0)
	p := mustScalePlan(t, w, c, config.Material{})
	original := w.vm(1)
	w.hook = func(r *http.Request, n int) (*http.Response, error, bool) {
		if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/workers-001") && n == 4 {
			return jsonResponse(r, 200, jsonBody(original)), nil, true
		}
		return nil, nil, false
	}
	result, err := w.service.ExecuteScale(context.Background(), c, config.Material{}, p, scaleApprove(p))
	if err == nil || len(w.mutations()) != 1 || result.Recovery == "" || result.Steps[0].State != "failed_or_uncertain" {
		t.Fatalf("VM existence after delete did not stop cleanup: %+v %v", result, err)
	}
}

func TestScaleResealedTamperedManifestStillFailsFreshRebuild(t *testing.T) {
	for _, kind := range []string{"asset-id", "delete-order", "desired-count"} {
		t.Run(kind, func(t *testing.T) {
			w := newScaleWorld(t, 3)
			c := shrinkConfig(1)
			p := mustScalePlan(t, w, c, config.Material{})
			switch kind {
			case "asset-id":
				p.Delete[0].Disks[0].ID = "/foreign/resource"
			case "delete-order":
				p.Delete[0], p.Delete[1] = p.Delete[1], p.Delete[0]
			case "desired-count":
				p.DesiredCount = 0
			}
			if err := p.Seal(); err != nil {
				t.Fatal(err)
			}
			result, err := w.service.ExecuteScale(context.Background(), c, config.Material{}, p, scaleApprove(p))
			if err == nil || result.MutationStarted || len(w.mutations()) != 0 {
				t.Fatalf("resealed modified plan executed: %+v %v", result, err)
			}
		})
	}
}
func TestScaleGrowthSpecAndMaterialAreBoundToReviewedPlan(t *testing.T) {
	for _, kind := range []string{"size", "material"} {
		t.Run(kind, func(t *testing.T) {
			w := newScaleWorld(t, 1)
			c := poolConfig(2)
			m := testMaterial(t)
			p := mustScalePlan(t, w, c, m)
			if kind == "size" {
				c.VM.Size = "Standard_D4s_v5"
			} else {
				m.CustomDataBase64 = base64.StdEncoding.EncodeToString([]byte("#!/bin/sh\necho changed-material\n"))
			}
			result, err := w.service.ExecuteScale(context.Background(), c, m, p, scaleApprove(p))
			if err == nil || result.MutationStarted || len(w.mutations()) != 0 {
				t.Fatalf("changed growth input executed: %+v %v", result, err)
			}
		})
	}
}
