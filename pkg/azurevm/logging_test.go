package azurevm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
)

func withCapturedLogger(t *testing.T, s *Service, buffer *bytes.Buffer, level slog.Leveler) *Service {
	t.Helper()
	logger := slog.New(slog.NewJSONHandler(buffer, &slog.HandlerOptions{Level: level}))
	result, err := New(s.subscription, s.cred, s.options, WithLogger(logger), WithLogger(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	return result
}
func providerLogRecords(t *testing.T, buffer *bytes.Buffer, forbidden ...string) []map[string]any {
	t.Helper()
	output := buffer.String()
	for _, value := range append(forbidden, "offline-test-token") {
		if value != "" && strings.Contains(output, value) {
			t.Fatalf("provider logs leaked forbidden value %q", value)
		}
	}
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("invalid structured log: %v", err)
		}
		if record["level"] == "ERROR" {
			t.Fatal("provider must leave final ERROR reporting to caller")
		}
		for _, key := range []string{"error", "body", "response", "request", "config", "material", "token", "ssh_public_key", "custom_data"} {
			if _, ok := record[key]; ok {
				t.Fatalf("unsafe structured attribute %q", key)
			}
		}
		if record["command"] == nil || record["stage"] == nil {
			t.Fatalf("progress lacks command/stage: %#v", record)
		}
		if value, ok := record["duration_ms"]; ok && value.(float64) < 0 {
			t.Fatal("negative operation duration")
		}
		records = append(records, record)
	}
	return records
}
func hasLogStage(records []map[string]any, command, stage string) bool {
	for _, record := range records {
		if record["command"] == command && record["stage"] == stage {
			return true
		}
	}
	return false
}

func TestInjectedDebugLoggerReportsCreateProgressWithoutSecrets(t *testing.T) {
	c := testConfig()
	c.Auth = config.Auth{Type: "service_principal", TenantID: "22222222-2222-2222-2222-222222222222", ClientID: "33333333-3333-3333-3333-333333333333", ClientSecretEnv: "LOG_TEST_SECRET_ENV"}
	t.Setenv(c.Auth.ClientSecretEnv, "SP_SECRET_VALUE_MARKER")
	c.Tags["private_note"] = "TAG_SECRET_MARKER"
	c.VM.SSHPublicKeyFile = "SSH_PATH_SECRET_MARKER"
	c.VM.CustomDataFile = "INIT_PATH_SECRET_MARKER"
	m := testMaterial(t)
	m.SSHPublicKey += " SSH_COMMENT_SECRET_MARKER"
	raw := "#cloud-config\nruncmd:\n  - echo INIT_BODY_SECRET_MARKER\n"
	m.CustomDataBase64 = base64.StdEncoding.EncodeToString([]byte(raw))
	original, _ := mockedService(t, createSteps())
	var output bytes.Buffer
	service := withCapturedLogger(t, original, &output, slog.LevelDebug)
	result, err := service.Create(context.Background(), c, m)
	if err != nil {
		t.Fatal(err)
	}
	records := providerLogRecords(t, &output, "SP_SECRET_VALUE_MARKER", c.Auth.ClientSecretEnv, "TAG_SECRET_MARKER", c.VM.SSHPublicKeyFile, c.VM.CustomDataFile, "SSH_COMMENT_SECRET_MARKER", m.SSHPublicKey, "INIT_BODY_SECRET_MARKER", m.CustomDataBase64)
	for _, stage := range []string{"started", "preflight", "nic_create_requested", "nic_created", "vm_create_requested", "completed"} {
		if !hasLogStage(records, "create", stage) {
			t.Fatalf("missing create stage %q", stage)
		}
	}
	var sawDuration, sawOperation bool
	for _, record := range records {
		if record["stage"] == "completed" {
			_, sawDuration = record["duration_ms"]
		}
		if record["operation_id"] == result.OperationID {
			sawOperation = true
		}
	}
	if !sawDuration || !sawOperation {
		t.Fatal("useful timing/operation metadata missing")
	}
}

func TestProviderLogsNeverIncludeSDKResponseOrTransportErrorsAtDebug(t *testing.T) {
	for _, tc := range []struct {
		name string
		step restStep
	}{
		{"response body", restStep{method: "GET", path: "/virtualMachines/worker", code: 403, body: `{"error":{"code":"AuthorizationFailed","message":"SDK_BODY_SECRET_MARKER"}}`}},
		{"transport error", restStep{method: "GET", path: "/virtualMachines/worker", respond: func(*http.Request) (*http.Response, error) {
			return nil, errors.New("https://host.invalid?token=URL_TOKEN_SECRET_MARKER")
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original, _ := mockedService(t, []restStep{tc.step})
			var output bytes.Buffer
			service := withCapturedLogger(t, original, &output, slog.LevelDebug)
			if _, err := service.Create(context.Background(), testConfig(), testMaterial(t)); err == nil {
				t.Fatal("fixture must fail")
			}
			records := providerLogRecords(t, &output, "SDK_BODY_SECRET_MARKER", "URL_TOKEN_SECRET_MARKER", "host.invalid")
			if !hasLogStage(records, "create", "stopped") {
				t.Fatal("failed operation lacks safe stop progress")
			}
		})
	}
}

func TestStatusDebugLogsDoNotDumpServerState(t *testing.T) {
	original, _ := mockedService(t, []restStep{{method: "GET", path: "/virtualMachines/worker", code: 200, body: `{"properties":{"provisioningState":"SERVER_STATE_SECRET_MARKER","instanceView":{"statuses":[{"code":"PowerState/SERVER_POWER_SECRET_MARKER","message":"SERVER_MESSAGE_SECRET_MARKER"}]}}}`}})
	var output bytes.Buffer
	service := withCapturedLogger(t, original, &output, slog.LevelDebug)
	if _, err := service.Status(context.Background(), testConfig()); err != nil {
		t.Fatal(err)
	}
	records := providerLogRecords(t, &output, "SERVER_STATE_SECRET_MARKER", "SERVER_POWER_SECRET_MARKER", "SERVER_MESSAGE_SECRET_MARKER")
	if !hasLogStage(records, "status", "read_requested") || !hasLogStage(records, "status", "read_completed") {
		t.Fatal("status read progress missing")
	}
}

func TestLogLevelFilteringAndDefaultDiscardAreCallerControlled(t *testing.T) {
	t.Run("INFO filters DEBUG reads", func(t *testing.T) {
		original, _ := mockedService(t, []restStep{{method: "GET", path: "/virtualMachines/worker", code: 200, body: `{"properties":{}}`}})
		var output bytes.Buffer
		service := withCapturedLogger(t, original, &output, slog.LevelInfo)
		if _, err := service.Status(context.Background(), testConfig()); err != nil {
			t.Fatal(err)
		}
		if output.Len() != 0 {
			t.Fatal("INFO logger emitted DEBUG-only status events")
		}
	})
	t.Run("default does not use global logger", func(t *testing.T) {
		var globalOutput bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&globalOutput, &slog.HandlerOptions{Level: slog.LevelDebug})))
		defer slog.SetDefault(previous)
		service, _ := mockedService(t, []restStep{{method: "POST", path: "/start", code: 200, body: `{}`}})
		if err := service.Start(context.Background(), testConfig()); err != nil {
			t.Fatal(err)
		}
		if globalOutput.Len() != 0 {
			t.Fatal("provider unexpectedly wrote through global slog logger")
		}
	})
	t.Run("WARN retains poweroff cost warning", func(t *testing.T) {
		original, _ := mockedService(t, []restStep{{method: "POST", path: "/powerOff", code: 200, body: `{}`}})
		var output bytes.Buffer
		service := withCapturedLogger(t, original, &output, slog.LevelWarn)
		if err := service.Stop(context.Background(), testConfig(), true); err != nil {
			t.Fatal(err)
		}
		records := providerLogRecords(t, &output)
		if len(records) != 1 || records[0]["stage"] != "poweroff_requested" || records[0]["allocation_retained"] != true {
			t.Fatalf("wrong filtered warning: %#v", records)
		}
	})
}

func TestPoolLoggingReportsSafeOutcomesAndPartialInventory(t *testing.T) {
	t.Run("existing pool slot", func(t *testing.T) {
		original, _ := mockedService(t, []restStep{{method: "GET", path: "/virtualMachines/workers-001", code: 200, body: jsonBody(poolVM("workers-001", "workers", "running", "Succeeded"))}})
		var output bytes.Buffer
		service := withCapturedLogger(t, original, &output, slog.LevelDebug)
		if _, err := service.CreatePool(context.Background(), poolConfig(1), testMaterial(t), nil); err != nil {
			t.Fatal(err)
		}
		records := providerLogRecords(t, &output)
		if !hasLogStage(records, "create-pool", "existing_not_modified") || !hasLogStage(records, "create-pool", "summary") {
			t.Fatal("pool outcomes not logged")
		}
		for _, record := range records {
			if record["pool"] != "workers" {
				t.Fatal("pool metadata missing")
			}
		}
	})
	t.Run("inventory partial", func(t *testing.T) {
		vm := poolVM("workers-001", "workers", "running", "Succeeded")
		original, _ := mockedService(t, []restStep{poolListStep(jsonBody(map[string]any{"value": []any{vm}})), {method: "GET", path: "/virtualMachines/workers-001", code: 403, body: `{"error":{"code":"AuthorizationFailed","message":"POOL_RESPONSE_SECRET_MARKER"}}`}})
		var output bytes.Buffer
		service := withCapturedLogger(t, original, &output, slog.LevelDebug)
		if _, err := service.PoolStatus(context.Background(), poolConfig(1)); err == nil {
			t.Fatal("fixture must be partial")
		}
		records := providerLogRecords(t, &output, "POOL_RESPONSE_SECRET_MARKER")
		if !hasLogStage(records, "pool-status", "inventory_page") || !hasLogStage(records, "pool-status", "inventory_partial") {
			t.Fatal("partial inventory progress missing")
		}
	})
}

func TestScaleLoggingReportsManifestAndStepsWithoutUnsafeInputs(t *testing.T) {
	w := newScaleWorld(t, 1)
	var output bytes.Buffer
	w.service = withCapturedLogger(t, w.service, &output, slog.LevelDebug)
	c := shrinkConfig(0)
	p := mustScalePlan(t, w, c, config.Material{})
	if _, err := w.service.ExecuteScale(context.Background(), c, config.Material{}, p, scaleApprove(p)); err != nil {
		t.Fatal(err)
	}
	records := providerLogRecords(t, &output)
	for _, tc := range []struct{ command, stage string }{{"scale-plan", "inventory_page"}, {"scale-plan", "vm_identity_verified"}, {"scale-plan", "deletion_assets_verified"}, {"scale-plan", "plan_ready"}, {"scale-apply", "manifest_rechecked"}, {"scale-apply", "step_requested"}, {"scale-apply", "step_completed"}, {"scale-apply", "completed"}} {
		if !hasLogStage(records, tc.command, tc.stage) {
			t.Fatalf("missing progress %s/%s", tc.command, tc.stage)
		}
	}
}

func TestScaleFailureLogsSafeProgressNotRawErrors(t *testing.T) {
	w := newScaleWorld(t, 1)
	var output bytes.Buffer
	w.service = withCapturedLogger(t, w.service, &output, slog.LevelDebug)
	c := shrinkConfig(0)
	p := mustScalePlan(t, w, c, config.Material{})
	w.hook = func(r *http.Request, _ int) (*http.Response, error, bool) {
		if r.Method == "DELETE" {
			return nil, errors.New("SCALE_TRANSPORT_SECRET_MARKER"), true
		}
		return nil, nil, false
	}
	if _, err := w.service.ExecuteScale(context.Background(), c, config.Material{}, p, scaleApprove(p)); err == nil {
		t.Fatal("fixture must fail")
	}
	records := providerLogRecords(t, &output, "SCALE_TRANSPORT_SECRET_MARKER")
	if !hasLogStage(records, "scale-apply", "step_stopped") {
		t.Fatal("uncertain scale step not logged safely")
	}
}

func TestInvalidTargetIsNotLoggedBeforeValidation(t *testing.T) {
	original, _ := mockedService(t, nil)
	var output bytes.Buffer
	service := withCapturedLogger(t, original, &output, slog.LevelDebug)
	c := testConfig()
	c.VM.Name = "INVALID/SECRET_MARKER"
	if err := service.Start(context.Background(), c); err == nil {
		t.Fatal("invalid config must fail")
	}
	if output.Len() != 0 {
		t.Fatal("invalid untrusted target was logged before validation")
	}
}
