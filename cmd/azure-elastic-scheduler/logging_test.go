package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/azurevm"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
)

func logRecords(t *testing.T, data string) []map[string]any {
	t.Helper()
	records := []map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(data), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("stderr contains non-JSON log: %s", line)
		}
		if record["time"] == nil || record["level"] == nil || record["msg"] == nil {
			t.Fatal(record)
		}
		records = append(records, record)
	}
	return records
}
func TestLoggingThresholdAndFormat(t *testing.T) {
	for _, level := range []string{"debug", "info", "warn", "error"} {
		var out bytes.Buffer
		l := newLogger(&out, config.Logging{Level: level, Format: "json"})
		l.Debug("d")
		l.Info("i")
		l.Warn("w")
		l.Error("e")
		records := logRecords(t, out.String())
		want := map[string]int{"debug": 4, "info": 3, "warn": 2, "error": 1}[level]
		if len(records) != want {
			t.Fatal(level, records)
		}
	}
	var out bytes.Buffer
	newLogger(&out, config.Logging{}).Info("plain", slog.String("stage", "test"))
	if !strings.Contains(out.String(), "level=INFO") || !strings.Contains(out.String(), "time=") || !strings.Contains(out.String(), "stage=test") {
		t.Fatal(out.String())
	}
}
func TestCLIYAMLLoggingPrecedenceAndJSONSeparation(t *testing.T) {
	file := fullFile(t)
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	write(t, file, append(data, []byte("logging:\n  level: error\n  format: json\n")...))
	cases := []struct {
		extra []string
		want  int
		text  bool
	}{
		{nil, 0, false}, {[]string{"--log-level", "debug"}, 4, false},
		{[]string{"--log-level", "info", "--log-format", "text"}, 3, true},
	}
	for _, tc := range cases {
		var out, logs bytes.Buffer
		args := append([]string{"create", "--dry-run", "--config", file}, tc.extra...)
		if err := runWithDependencies(context.Background(), args, &out, &logs, noService(t)); err != nil {
			t.Fatal(err)
		}
		decodeResult(t, &out)
		if tc.text {
			if !strings.Contains(logs.String(), "level=INFO") {
				t.Fatal(logs.String())
			}
			continue
		}
		records := logRecords(t, logs.String())
		if len(records) != tc.want {
			t.Fatal(tc.extra, records)
		}
		for _, record := range records {
			if record["command"] != "create" || record["stage"] == nil {
				t.Fatal(record)
			}
		}
	}
}
func TestFinalErrorOnceBootstrapLoggerAndNoSecretEcho(t *testing.T) {
	// Failure before configuration must still honor valid explicit logging flags.
	cases := [][]string{
		{"create", "--dry-run", "--config", "/missing/PATH_SECRET_SENTINEL", "--log-format", "json"},
		{"plan", "--config", "x", "--count", "FLAG_SECRET_SENTINEL", "--log-format", "json"},
		{"plan", "--config", "x", "--FLAG_NAME_SECRET_SENTINEL", "--log-format", "json"},
		{"plan", "--config", "x", "--log-level", "LOG_VALUE_SECRET_SENTINEL", "--log-format", "json"},
	}
	for _, args := range cases {
		var out, logs bytes.Buffer
		if err := runWithDependencies(context.Background(), args, &out, &logs, noService(t)); err == nil {
			t.Fatal(args)
		}
		records := logRecords(t, logs.String())
		if len(records) != 1 || records[0]["level"] != "ERROR" || out.Len() != 0 {
			t.Fatal(records, out.String())
		}
		if strings.Contains(logs.String(), "SECRET_SENTINEL") {
			t.Fatal(logs.String())
		}
	}
	// Unknown YAML keys/values and missing env names are never replayed into logs.
	bad := filepath.Join(t.TempDir(), "bad.yaml")
	write(t, bad, []byte(targetYAML+"unknown: YAML_SECRET_SENTINEL\n"))
	target := filepath.Join(t.TempDir(), "target.yaml")
	write(t, target, []byte(strings.Replace(targetYAML, "AES_TEST_SECRET", "SECRET_ENV_NAME_SENTINEL", 1)))
	t.Setenv("SECRET_ENV_NAME_SENTINEL", "")
	for _, file := range []string{bad, target} {
		var out, logs bytes.Buffer
		if err := run(context.Background(), []string{"status", "--config", file, "--log-level", "debug", "--log-format", "json"}, &out, &logs); err == nil {
			t.Fatal("expected error")
		}
		n := 0
		for _, r := range logRecords(t, logs.String()) {
			if r["level"] == "ERROR" {
				n++
			}
		}
		if n != 1 || strings.Contains(logs.String(), "SECRET_") {
			t.Fatal(logs.String())
		}
	}
}
func TestLoggingInvalidFlagsAndYAMLFailBeforeCredential(t *testing.T) {
	for _, extra := range [][]string{{"--log-level", "TRACE"}, {"--log-format", "yaml"}, {"--log-level="}, {"--log-format="}} {
		var out, logs bytes.Buffer
		args := append([]string{"status", "--config", "/must-not-read"}, extra...)
		err := runWithDependencies(context.Background(), args, &out, &logs, noService(t))
		if err == nil || strings.Contains(err.Error(), "read config") {
			t.Fatal(err)
		}
	}
	for _, yaml := range []string{"logging:\n  level: verbose\n", "logging:\n  format: xml\n", "logging:\n  extra: secret\n"} {
		file := filepath.Join(t.TempDir(), "bad.yaml")
		write(t, file, []byte(targetYAML+yaml))
		var out, logs bytes.Buffer
		if err := runWithDependencies(context.Background(), []string{"status", "--config", file, "--log-level", "info"}, &out, &logs, noService(t)); err == nil {
			t.Fatal(yaml)
		}
	}
}
func TestLoggingDoesNotChangeScaleSpecDigest(t *testing.T) {
	c := config.Config{Version: 1, VM: config.VM{Name: "workers"}}
	a, err := azurevm.ConfigSpecDigest(c, config.Material{})
	if err != nil {
		t.Fatal(err)
	}
	c.Logging = config.Logging{Level: "debug", Format: "json"}
	b, err := azurevm.ConfigSpecDigest(c, config.Material{})
	if err != nil || a != b {
		t.Fatal(a, b, err)
	}
}

type secretFailWriter struct{}

func (secretFailWriter) Write([]byte) (int, error) { return 0, errors.New("OUTPUT_SECRET_SENTINEL") }
func TestOutputFailureLogIsSafe(t *testing.T) {
	var logs bytes.Buffer
	err := runWithDependencies(context.Background(), []string{"create", "--config", fullFile(t), "--dry-run", "--log-format", "json"}, secretFailWriter{}, &logs, noService(t))
	if err == nil || strings.Contains(err.Error()+logs.String(), "OUTPUT_SECRET_SENTINEL") {
		t.Fatal(err, logs.String())
	}
	n := 0
	for _, r := range logRecords(t, logs.String()) {
		if r["level"] == "ERROR" {
			n++
		}
	}
	if n != 1 {
		t.Fatal(logs.String())
	}
}

func TestCLIEntryPointDisablesRawSDKLogging(t *testing.T) {
	if os.Getenv("AES_TEST_SDK_LOG_HELPER") == "1" {
		os.Args = []string{"azure-elastic-scheduler", "--help"}
		main()
		c := config.Config{Version: 1, Azure: config.Azure{SubscriptionID: "11111111-1111-4111-8111-111111111111", ResourceGroup: "rg-test", Cloud: "public"}, Auth: config.Auth{Type: "azure_cli"}, VM: config.VM{Name: "vm-test"}}
		calls := []string{}
		deps := readOnlyDeps(t, &calls, func(r *http.Request) *http.Response {
			return dryResponse(r, 400, `{"error":{"code":"BadRequest","message":"RAW_SDK_BODY_SENTINEL"}}`)
		})
		service, err := deps.newService(c, newLogger(io.Discard, config.Logging{}), true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := service.Status(context.Background(), c); err == nil {
			t.Fatal("expected mocked SDK error")
		}
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(exe, "-test.run=^TestCLIEntryPointDisablesRawSDKLogging$")
	command.Env = append(os.Environ(), "AES_TEST_SDK_LOG_HELPER=1", "AZURE_SDK_GO_LOGGING=all")
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		t.Fatal(err, stdout.String(), stderr.String())
	}
	if stderr.Len() != 0 || strings.Contains(stdout.String(), "RAW_SDK_BODY_SENTINEL") {
		t.Fatal("raw SDK logging bypassed CLI policy", stderr.String(), stdout.String())
	}
}
