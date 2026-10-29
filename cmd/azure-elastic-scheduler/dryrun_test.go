package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/azurevm"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
)

func noService(t *testing.T) runDependencies {
	t.Helper()
	return runDependencies{newService: func(config.Config, *slog.Logger, bool) (lifecycleService, error) {
		t.Fatal("offline command constructed credentials or Azure clients")
		return nil, errors.New("unreachable")
	}}
}
func assertNoPath(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("unexpected local side effect at %s: %v", path, err)
	}
}
func decodeResult(t *testing.T, out *bytes.Buffer) map[string]any {
	t.Helper()
	var result map[string]any
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("stdout is not one JSON result: %v %s", err, out.String())
	}
	return result
}
func TestDryRunOfflineNoCredentialNoStateNoYes(t *testing.T) {
	t.Setenv("AES_TEST_SECRET", "AUTH_VALUE_SENTINEL")
	full := fullFile(t)
	target := filepath.Join(t.TempDir(), "target.yaml")
	write(t, target, []byte(targetYAML+"  ssh_public_key_file: /missing/key\n  custom_data_file: /missing/init\n"))
	for _, tc := range []struct {
		command, file, operation string
		extra                    []string
	}{
		{"create", full, "", nil}, {"create", full, "", []string{"--count", "5", "--pool", "workers"}},
		{"start", target, "start", nil}, {"stop", target, "deallocate", nil}, {"stop", target, "poweroff", []string{"--poweroff"}},
		{"plan", full, "", nil}, {"validate", full, "", nil},
	} {
		t.Run(tc.command+tc.operation+strings.Join(tc.extra, "_"), func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "must-not-exist")
			var out, logs bytes.Buffer
			args := append([]string{tc.command, "--config", tc.file, "--dry-run", "--state-dir", state, "--log-level", "debug", "--log-format", "json"}, tc.extra...)
			if err := runWithDependencies(context.Background(), args, &out, &logs, noService(t)); err != nil {
				t.Fatal(err)
			}
			result := decodeResult(t, &out)
			assertNoPath(t, state)
			if tc.operation != "" && (result["operation"] != tc.operation || result["dry_run"] != true || result["azure_checked"] != false) {
				t.Fatal(result)
			}
			if tc.command == "create" && result["mode"] != "offline_no_azure_calls" {
				t.Fatal(result)
			}
			for _, secret := range []string{"AUTH_VALUE_SENTINEL", "TOP_SECRET_SCRIPT_TEST", "TOP_SECRET_TAG_TEST", "ssh-ed25519", "AES_TEST_SECRET", base64.StdEncoding.EncodeToString([]byte("TOP_SECRET_SCRIPT_TEST"))} {
				if strings.Contains(logs.String()+out.String(), secret) {
					t.Fatalf("leaked %q", secret)
				}
			}
		})
	}
}

type dryCredential struct{}

func (dryCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "TOKEN_SENTINEL", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

type dryTransport func(*http.Request) (*http.Response, error)

func (f dryTransport) Do(r *http.Request) (*http.Response, error) { return f(r) }
func dryResponse(r *http.Request, code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}
func readOnlyDeps(t *testing.T, calls *[]string, respond func(*http.Request) *http.Response) runDependencies {
	t.Helper()
	return runDependencies{newService: func(c config.Config, l *slog.Logger, readOnly bool) (lifecycleService, error) {
		if !readOnly {
			t.Fatal("dry-run did not request read-only service")
		}
		return azurevm.New(c.Azure.SubscriptionID, dryCredential{}, &arm.ClientOptions{ClientOptions: azcore.ClientOptions{
			Retry: policy.RetryOptions{MaxRetries: -1}, PerCallPolicies: []policy.Policy{readOnlyARMPolicy{}},
			Transport: dryTransport(func(r *http.Request) (*http.Response, error) {
				*calls = append(*calls, r.Method+" "+r.URL.Path)
				if r.Method != http.MethodGet {
					t.Fatalf("dry-run attempted mutation: %s", r.Method)
				}
				return respond(r), nil
			}),
		}}, azurevm.WithLogger(l))
	}}
}
func TestScaleDryRunOnlineNoStateOptionalOutputAndApplyDrift(t *testing.T) {
	file := scaleConfigFile(t)
	state := filepath.Join(t.TempDir(), "state-must-not-exist")
	planFile := filepath.Join(t.TempDir(), "reviewed.json")
	calls := []string{}
	deps := readOnlyDeps(t, &calls, func(r *http.Request) *http.Response { return dryResponse(r, 200, `{"value":[]}`) })
	var out, logs bytes.Buffer
	base := []string{"scale", "--config", file, "--dry-run", "--state-dir", state, "--log-format", "json", "--log-level", "debug"}
	if err := runWithDependencies(context.Background(), base, &out, &logs, deps); err != nil {
		t.Fatal(err)
	}
	result := decodeResult(t, &out)
	if result["desired_count"] != float64(0) || len(calls) != 1 {
		t.Fatal(result, calls)
	}
	assertNoPath(t, state)
	assertNoPath(t, planFile)
	out.Reset()
	logs.Reset()
	if err := runWithDependencies(context.Background(), append(base, "--plan-out", planFile), &out, &logs, deps); err != nil {
		t.Fatal(err)
	}
	reviewed, err := loadScalePlan(planFile)
	if err != nil {
		t.Fatal(err)
	}
	if reviewed.DesiredCount != 0 {
		t.Fatal(reviewed)
	}
	assertNoPath(t, state)
	out.Reset()
	logs.Reset()
	if err := runWithDependencies(context.Background(), append(base, "--apply-plan", planFile), &out, &logs, deps); err != nil {
		t.Fatal(err)
	}
	result = decodeResult(t, &out)
	if result["dry_run"] != true || result["manifest_matches"] != true {
		t.Fatal(result)
	}
	assertNoPath(t, state)
	// Re-sealing an edited manifest is not enough: the current read-only plan must match.
	reviewed.Warnings = []string{"TAMPERED_MANIFEST_SENTINEL"}
	if err := reviewed.Seal(); err != nil {
		t.Fatal(err)
	}
	changed := filepath.Join(t.TempDir(), "changed.json")
	if err := saveExclusiveJSON(changed, reviewed); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	logs.Reset()
	err = runWithDependencies(context.Background(), append(base, "--apply-plan", changed), &out, &logs, deps)
	if err == nil || !strings.Contains(err.Error(), "changed since planning") || out.Len() != 0 {
		t.Fatal(err, out.String())
	}
	if strings.Contains(logs.String(), "TAMPERED_MANIFEST_SENTINEL") || strings.Contains(logs.String(), "TOKEN_SENTINEL") {
		t.Fatal(logs.String())
	}
	assertNoPath(t, state)
}
func TestScaleDryRunBypassesExistingRecoveryWithoutChangingIt(t *testing.T) {
	file := scaleConfigFile(t)
	c, err := config.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	state, err := newOperationState(c, dir)
	if err != nil {
		t.Fatal(err)
	}
	write(t, state.lock, []byte("pending lock evidence"))
	write(t, state.pending, []byte("pending journal evidence"))
	calls := []string{}
	deps := readOnlyDeps(t, &calls, func(r *http.Request) *http.Response { return dryResponse(r, 200, `{"value":[]}`) })
	var out, logs bytes.Buffer
	if err := runWithDependencies(context.Background(), []string{"scale", "--config", file, "--dry-run", "--state-dir", dir}, &out, &logs, deps); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{state.lock: "pending lock evidence", state.pending: "pending journal evidence"} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("state changed: %s %v", got, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatal(entries, err)
	}
}
func TestDryRunScaleMalformedAndInvalidFlagsBeforeCredentials(t *testing.T) {
	file := scaleConfigFile(t)
	malformed := filepath.Join(t.TempDir(), "bad.json")
	write(t, malformed, []byte(`{"version":1,"version":2,"secret":"MANIFEST_SECRET_SENTINEL"}`))
	cases := [][]string{
		{"scale", "--dry-run", "--apply-plan", malformed},
		{"scale", "--dry-run", "--apply-plan", malformed, "--count", "0"},
		{"scale", "--dry-run", "--apply-plan", malformed, "--plan-out", "p"},
		{"scale", "--dry-run", "--count", "-1"}, {"scale", "--dry-run", "--count", "101"},
		{"scale", "--dry-run", "--plan-out="}, {"create", "--dry-run", "--count", "0"},
		{"stop", "--dry-run", "--count", "1"}, {"start", "--dry-run", "--pool", "workers"},
	}
	for _, args := range cases {
		var out, logs bytes.Buffer
		args = append(args, "--config", file, "--log-format", "json")
		err := runWithDependencies(context.Background(), args, &out, &logs, noService(t))
		if err == nil {
			t.Fatal("accepted", args)
		}
		if out.Len() != 0 || strings.Contains(logs.String(), "MANIFEST_SECRET_SENTINEL") {
			t.Fatal(out.String(), logs.String())
		}
	}
}
func TestReadOnlyARMPolicyBlocksEveryMutatingMethod(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		req, err := runtime.NewRequest(context.Background(), method, "https://management.azure.com/resource")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := (readOnlyARMPolicy{}).Do(req); err == nil {
			t.Fatal("write was not blocked", method)
		}
	}
}

func TestScaleGrowthDryRunAndStatusUseOnlyReads(t *testing.T) {
	full := fullFile(t)
	state := filepath.Join(t.TempDir(), "no-state")
	calls := []string{}
	deps := readOnlyDeps(t, &calls, func(r *http.Request) *http.Response {
		switch {
		case strings.HasSuffix(r.URL.Path, "/virtualMachines"):
			return dryResponse(r, 200, `{"value":[]}`)
		case strings.Contains(r.URL.Path, "/images/"):
			return dryResponse(r, 200, `{"location":"eastus","properties":{"storageProfile":{"osDisk":{"osType":"Linux","osState":"Generalized","diskSizeGB":32}}}}`)
		default:
			return dryResponse(r, 404, `{"error":{"code":"ResourceNotFound","message":"RAW_BODY_SENTINEL"}}`)
		}
	})
	var out, logs bytes.Buffer
	err := runWithDependencies(context.Background(), []string{"scale", "--config", full, "--count", "2", "--pool", "workers", "--dry-run", "--state-dir", state, "--log-level", "debug", "--log-format", "json"}, &out, &logs, deps)
	if err != nil {
		t.Fatal(err)
	}
	r := decodeResult(t, &out)
	if r["desired_count"] != float64(2) || len(r["create"].([]any)) != 2 {
		t.Fatal(r)
	}
	if len(calls) < 4 || strings.Contains(logs.String(), "RAW_BODY_SENTINEL") {
		t.Fatal(calls, logs.String())
	}
	assertNoPath(t, state)
	target := filepath.Join(t.TempDir(), "target.yaml")
	write(t, target, []byte(targetYAML))
	calls = nil
	deps = readOnlyDeps(t, &calls, func(r *http.Request) *http.Response {
		return dryResponse(r, 200, `{"properties":{"provisioningState":"Succeeded","instanceView":{"statuses":[{"code":"PowerState/running"}]}}}`)
	})
	out.Reset()
	logs.Reset()
	if err := runWithDependencies(context.Background(), []string{"status", "--config", target, "--dry-run", "--state-dir", state}, &out, &logs, deps); err != nil {
		t.Fatal(err)
	}
	r = decodeResult(t, &out)
	if r["power_state"] != "running" || len(calls) != 1 {
		t.Fatal(r, calls)
	}
	assertNoPath(t, state)
}
