package azurevm

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"golang.org/x/crypto/ssh"
)

const testSubscription = "11111111-1111-1111-1111-111111111111"

type fakeCredential struct{}

func (fakeCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "offline-test-token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

type requestRecord struct {
	method, path string
	header       http.Header
	body         []byte
}
type restStep struct {
	method, path string
	code         int
	body         string
	respond      func(*http.Request) (*http.Response, error)
}

func jsonResponse(r *http.Request, code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}
func mockedService(t *testing.T, steps []restStep) (*Service, *[]requestRecord) {
	t.Helper()
	records := []requestRecord{}
	transport := transportFunc(func(r *http.Request) (*http.Response, error) {
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		var data []byte
		var err error
		if r.Body != nil {
			data, err = io.ReadAll(r.Body)
		}
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, requestRecord{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: data})
		i := len(records) - 1
		if i >= len(steps) {
			t.Fatalf("unexpected REST request %s %s", r.Method, r.URL.Path)
		}
		step := steps[i]
		if r.Method != step.method || !strings.Contains(r.URL.Path, step.path) {
			t.Fatalf("request %d: got %s %s, want %s *%s*", i, r.Method, r.URL.Path, step.method, step.path)
		}
		if step.respond != nil {
			return step.respond(r)
		}
		return jsonResponse(r, step.code, step.body), nil
	})
	service, err := New(testSubscription, fakeCredential{}, &arm.ClientOptions{ClientOptions: azcore.ClientOptions{Transport: transport, Retry: policy.RetryOptions{MaxRetries: -1}}})
	if err != nil {
		t.Fatal(err)
	}
	return service, &records
}
func testConfig() config.Config {
	return config.Config{
		Version: 1, Azure: config.Azure{SubscriptionID: testSubscription, ResourceGroup: "rg-test", Location: "eastus", Cloud: "public"},
		Auth: config.Auth{Type: "azure_cli"},
		VM: config.VM{Name: "worker", Size: "Standard_D2s_v5", AdminUsername: "azureuser", SSHPublicKeyFile: "not-read-by-service.pub",
			ImageID:   "/subscriptions/" + testSubscription + "/resourceGroups/rg-images/providers/Microsoft.Compute/images/worker-image",
			OSDisk:    config.Disk{SizeGiB: 64, SKU: "Premium_LRS"},
			DataDisks: []config.DataDisk{{LUN: 0, SizeGiB: 128, SKU: "StandardSSD_LRS"}, {LUN: 3, SizeGiB: 256, SKU: "Premium_LRS"}},
		},
		Network: config.Network{SubnetID: "/subscriptions/" + testSubscription + "/resourceGroups/rg-network/providers/Microsoft.Network/virtualNetworks/vnet/subnets/workers"},
		Tags:    map[string]string{"environment": "test"},
	}
}
func testMaterial(t *testing.T) config.Material {
	t.Helper()
	key, err := ssh.NewPublicKey(ed25519.PublicKey(make([]byte, ed25519.PublicKeySize)))
	if err != nil {
		t.Fatal(err)
	}
	return config.Material{SSHPublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), CustomDataBase64: base64.StdEncoding.EncodeToString([]byte("#cloud-config\nruncmd:\n  - echo test\n"))}
}

const notFound = `{"error":{"code":"ResourceNotFound","message":"not found"}}`
const managedImage = `{"location":"eastus","properties":{"storageProfile":{"osDisk":{"osType":"Linux","osState":"Generalized","diskSizeGB":32}}}}`

func createSteps() []restStep {
	return []restStep{
		{method: "GET", path: "/virtualMachines/worker", code: 404, body: notFound},
		{method: "GET", path: "/images/worker-image", code: 200, body: managedImage},
		{method: "GET", path: "/networkInterfaces/worker-nic-", code: 404, body: notFound},
		{method: "PUT", path: "/networkInterfaces/worker-nic-", respond: func(r *http.Request) (*http.Response, error) {
			return jsonResponse(r, 200, fmt.Sprintf(`{"id":%q,"location":"eastus","properties":{"provisioningState":"Succeeded"}}`, r.URL.Path)), nil
		}},
		{method: "PUT", path: "/virtualMachines/worker", respond: func(r *http.Request) (*http.Response, error) {
			return jsonResponse(r, 200, fmt.Sprintf(`{"id":%q,"location":"eastus","properties":{"provisioningState":"Succeeded"}}`, r.URL.Path)), nil
		}},
	}
}
func assertNoDelete(t *testing.T, records []requestRecord) {
	t.Helper()
	for _, r := range records {
		if r.method == "DELETE" {
			t.Fatal("automatic deletion is forbidden")
		}
	}
}

func TestCreateUsesOfficialSDKAndCreateOnlyVMPayload(t *testing.T) {
	service, records := mockedService(t, createSteps())
	c := testConfig()
	material := testMaterial(t)
	result, err := service.Create(context.Background(), c, material)
	if err != nil {
		t.Fatal(err)
	}
	if len(*records) != 5 {
		t.Fatalf("got %d requests, want 5", len(*records))
	}
	if result.Stage != "arm_succeeded" || result.InitStatus != "not_verified" || result.Recovery != "" {
		t.Fatalf("unexpected result: %+v", result)
	}
	if len(result.OperationID) != 32 || !strings.HasSuffix(result.NICID, result.OperationID) {
		t.Fatalf("missing unique ownership IDs: %+v", result)
	}
	vmRequest := (*records)[4]
	if vmRequest.header.Get("If-None-Match") != "*" {
		t.Fatal("VM write missing If-None-Match: *")
	}
	for _, record := range *records {
		if strings.Contains(string(record.body), "offline-test-token") {
			t.Fatal("token leaked into payload")
		}
	}
	var nic map[string]any
	if err := json.Unmarshal((*records)[3].body, &nic); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string((*records)[3].body), "publicIPAddress") {
		t.Fatal("NIC must not create or attach a public IP")
	}
	nicTags := nic["tags"].(map[string]any)
	if nicTags["aes-operation"] != result.OperationID || nicTags["aes-vm"] != c.VM.Name {
		t.Fatal("NIC lacks ownership tags")
	}
	var vm map[string]any
	if err := json.Unmarshal(vmRequest.body, &vm); err != nil {
		t.Fatal(err)
	}
	if vm["tags"].(map[string]any)["aes-operation"] != result.OperationID {
		t.Fatal("VM lacks ownership tag")
	}
	properties := vm["properties"].(map[string]any)
	profile := properties["osProfile"].(map[string]any)
	if profile["customData"] != material.CustomDataBase64 {
		t.Fatal("custom data must be encoded exactly once")
	}
	if _, ok := profile["adminPassword"]; ok {
		t.Fatal("password authentication must not be configured")
	}
	linux := profile["linuxConfiguration"].(map[string]any)
	if linux["disablePasswordAuthentication"] != true {
		t.Fatal("password auth must be disabled")
	}
	storage := properties["storageProfile"].(map[string]any)
	osDisk := storage["osDisk"].(map[string]any)
	if osDisk["diskSizeGB"] != float64(64) || osDisk["deleteOption"] != "Detach" || osDisk["createOption"] != "FromImage" {
		t.Fatalf("unsafe OS disk: %#v", osDisk)
	}
	if osDisk["managedDisk"].(map[string]any)["storageAccountType"] != "Premium_LRS" {
		t.Fatal("wrong OS disk SKU")
	}
	data := storage["dataDisks"].([]any)
	if len(data) != 2 {
		t.Fatalf("got %d data disks", len(data))
	}
	for i, entry := range data {
		disk := entry.(map[string]any)
		expected := c.VM.DataDisks[i]
		if disk["deleteOption"] != "Detach" || disk["createOption"] != "Empty" || disk["diskSizeGB"] != float64(expected.SizeGiB) || disk["lun"] != float64(expected.LUN) {
			t.Fatalf("wrong data disk: %#v", disk)
		}
		if disk["managedDisk"].(map[string]any)["storageAccountType"] != expected.SKU {
			t.Fatal("wrong data disk SKU")
		}
		if !strings.Contains(disk["name"].(string), result.OperationID) {
			t.Fatal("data disk name must carry operation ID for recovery")
		}
	}
	network := properties["networkProfile"].(map[string]any)["networkInterfaces"].([]any)[0].(map[string]any)
	if network["id"] != result.NICID || network["properties"].(map[string]any)["deleteOption"] != "Detach" {
		t.Fatal("NIC reference mismatch or destructive delete policy")
	}
	assertNoDelete(t, *records)
}

func TestCreateRefusesExistingResourcesAndNon404Errors(t *testing.T) {
	cases := []struct {
		name  string
		steps []restStep
		want  string
	}{
		{"existing VM", []restStep{{method: "GET", path: "/virtualMachines/worker", code: 200, body: `{"properties":{}}`}}, "VM already exists"},
		{"VM forbidden", []restStep{{method: "GET", path: "/virtualMachines/worker", code: 403, body: `{"error":{"code":"AuthorizationFailed","message":"SECRET response body"}}`}}, "Azure HTTP 403"},
		{"existing NIC", append(createSteps()[:2], restStep{method: "GET", path: "/networkInterfaces/worker-nic-", code: 200, body: `{"properties":{}}`}), "NIC name already exists"},
		{"NIC forbidden", append(createSteps()[:2], restStep{method: "GET", path: "/networkInterfaces/worker-nic-", code: 403, body: `{"error":{"code":"AuthorizationFailed","message":"SECRET response body"}}`}), "Azure HTTP 403"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service, records := mockedService(t, tc.steps)
			_, err := service.Create(context.Background(), testConfig(), testMaterial(t))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "SECRET") {
				t.Fatal("error exposes response body")
			}
			for _, r := range *records {
				if r.method != "GET" {
					t.Fatalf("unexpected write after preflight failure: %s", r.method)
				}
			}
		})
	}
}

func TestCreateFailureReturnsRecoveryIDsWithoutCleanup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failAt int
		stage  string
	}{
		{"NIC rejected", 3, "nic_create_requested"},
		{"VM concurrent creation rejected", 4, "nic_created_vm_create_requested"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := createSteps()[:tc.failAt+1]
			steps[tc.failAt].respond = nil
			steps[tc.failAt].code = 412
			steps[tc.failAt].body = `{"error":{"code":"PreconditionFailed","message":"private initialization content"}}`
			service, records := mockedService(t, steps)
			result, err := service.Create(context.Background(), testConfig(), testMaterial(t))
			if err == nil || !strings.Contains(err.Error(), "PreconditionFailed") {
				t.Fatalf("unexpected error: %v", err)
			}
			if result.Stage != tc.stage || result.OperationID == "" || result.NICID == "" || result.VMID == "" || result.Recovery == "" {
				t.Fatalf("missing recovery info: %+v", result)
			}
			if strings.Contains(err.Error(), "private initialization") {
				t.Fatal("error leaked response content")
			}
			assertNoDelete(t, *records)
		})
	}
}

func TestCreateNICResponseIDMismatchStopsBeforeVM(t *testing.T) {
	steps := createSteps()[:4]
	steps[3].respond = nil
	steps[3].code = 200
	steps[3].body = `{"id":"/wrong-resource","properties":{"provisioningState":"Succeeded"}}`
	service, records := mockedService(t, steps)
	result, err := service.Create(context.Background(), testConfig(), testMaterial(t))
	if err == nil || !strings.Contains(err.Error(), "ID mismatch") {
		t.Fatalf("unexpected error %v", err)
	}
	if result.Recovery == "" || len(*records) != 4 {
		t.Fatalf("unexpected recovery result: %+v", result)
	}
	assertNoDelete(t, *records)
}

func TestCreateTransportFailureRetainsPotentialResources(t *testing.T) {
	steps := createSteps()[:5]
	steps[4].respond = func(*http.Request) (*http.Response, error) { return nil, errors.New("network failure with SECRET") }
	service, records := mockedService(t, steps)
	result, err := service.Create(context.Background(), testConfig(), testMaterial(t))
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("unexpected unsafe error: %v", err)
	}
	if result.NICID == "" || result.Recovery == "" {
		t.Fatal("uncertain VM creation must retain recovery record")
	}
	assertNoDelete(t, *records)
}

func TestLifecycleRESTActionsDoNotReadLocalFiles(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		run        func(*Service, config.Config) error
	}{
		{"start", "/start", func(s *Service, c config.Config) error { return s.Start(context.Background(), c) }},
		{"stop defaults deallocate", "/deallocate", func(s *Service, c config.Config) error { return s.Stop(context.Background(), c, false) }},
		{"explicit poweroff", "/powerOff", func(s *Service, c config.Config) error { return s.Stop(context.Background(), c, true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, records := mockedService(t, []restStep{{method: "POST", path: tc.path, code: 200, body: `{}`}})
			c := testConfig()
			c.VM.SSHPublicKeyFile = "/missing/key.pub"
			c.VM.CustomDataFile = "/missing/init.sh"
			c.VM.ImageID = ""
			c.VM.OSDisk = config.Disk{}
			if err := tc.run(service, c); err != nil {
				t.Fatal(err)
			}
			if len(*records) != 1 {
				t.Fatalf("got %d requests", len(*records))
			}
		})
	}
}

func TestStatusSeparatesARMAndWorkloadReadiness(t *testing.T) {
	service, records := mockedService(t, []restStep{{method: "GET", path: "/virtualMachines/worker", respond: func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("$expand") != "instanceView" {
			t.Fatalf("missing instanceView expansion: %s", r.URL.RawQuery)
		}
		return jsonResponse(r, 200, `{"properties":{"provisioningState":"Succeeded","instanceView":{"statuses":[{"code":"ProvisioningState/succeeded"},{"code":"PowerState/running","message":"SECRET"}]}}}`), nil
	}}})
	c := testConfig()
	c.VM.SSHPublicKeyFile = "/missing/key.pub"
	c.VM.CustomDataFile = "/missing/init.sh"
	result, err := service.Status(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if result.PowerState != "running" || result.ProvisioningState != "Succeeded" || result.InitStatus != "not_verified" {
		t.Fatalf("unexpected status: %+v", result)
	}
	if len(*records) != 1 {
		t.Fatal("status should be one read-only call")
	}
	encoded, _ := json.Marshal(result)
	if strings.Contains(string(encoded), "SECRET") {
		t.Fatal("status exposes server message")
	}
}

func TestServiceRejectsSubscriptionMismatchBeforeREST(t *testing.T) {
	service, records := mockedService(t, nil)
	c := testConfig()
	c.Azure.SubscriptionID = "22222222-2222-2222-2222-222222222222"
	if err := service.Start(context.Background(), c); err == nil {
		t.Fatal("expected subscription mismatch")
	}
	if len(*records) != 0 {
		t.Fatal("invalid target must not call Azure")
	}
}

func TestSafeErrorSanitizesSDKAndCredentialDetails(t *testing.T) {
	for _, err := range []error{errors.New("secret token"), &azcore.ResponseError{StatusCode: 400, ErrorCode: "bad\nsecret token"}} {
		got := safeError("operation", err).Error()
		if strings.Contains(got, "secret token") {
			t.Fatalf("secret leaked: %s", got)
		}
	}
	if got := safeError("create", context.DeadlineExceeded); got == nil || !strings.Contains(got.Error(), "may still be running") {
		t.Fatalf("timeout lacks uncertainty warning: %v", got)
	}
	if got := safeError("create", context.Canceled); got == nil || !strings.Contains(got.Error(), "query status") {
		t.Fatalf("cancel lacks recovery warning: %v", got)
	}
	for _, sentinel := range []error{context.Canceled, context.DeadlineExceeded} {
		if got := safeError("create", fmt.Errorf("wrapped: %w", sentinel)); !errors.Is(got, sentinel) {
			t.Fatalf("context sentinel not preserved: %v", got)
		}
	}
	if safeError("noop", nil) != nil {
		t.Fatal("nil error must remain nil")
	}
}

func TestCreatePollingCancellationRetainsResources(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	steps := createSteps()[:4]
	steps[3].respond = func(r *http.Request) (*http.Response, error) {
		response := jsonResponse(r, 201, fmt.Sprintf(`{"id":%q,"properties":{"provisioningState":"Creating"}}`, r.URL.Path))
		response.Header.Set("Azure-AsyncOperation", "https://management.azure.com/operations/nic-operation")
		cancel()
		return response, nil
	}
	service, records := mockedService(t, steps)
	result, err := service.Create(ctx, testConfig(), testMaterial(t))
	if err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("unexpected polling result: %v", err)
	}
	if result.Stage != "nic_create_requested" || result.NICID == "" || result.Recovery == "" {
		t.Fatalf("missing recovery record: %+v", result)
	}
	assertNoDelete(t, *records)
}

func TestCreateRejectsInvalidMaterialBeforeAnyAzureCall(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*config.Config, *config.Material)
	}{
		{"missing SSH key", func(_ *config.Config, m *config.Material) { m.SSHPublicKey = "" }},
		{"invalid base64", func(_ *config.Config, m *config.Material) { m.CustomDataBase64 = "not base64" }},
		{"double encoded data", func(_ *config.Config, m *config.Material) {
			m.CustomDataBase64 = base64.StdEncoding.EncodeToString([]byte(m.CustomDataBase64))
		}},
		{"oversized data", func(_ *config.Config, m *config.Material) {
			m.CustomDataBase64 = base64.StdEncoding.EncodeToString([]byte("#!" + strings.Repeat("x", 65534)))
		}},
		{"configured but missing data", func(c *config.Config, m *config.Material) { c.VM.CustomDataFile = "init.sh"; m.CustomDataBase64 = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, records := mockedService(t, nil)
			c, m := testConfig(), testMaterial(t)
			tc.alter(&c, &m)
			if _, err := service.Create(context.Background(), c, m); err == nil {
				t.Fatal("invalid material accepted")
			}
			if len(*records) != 0 {
				t.Fatal("invalid material caused Azure calls")
			}
		})
	}
}
