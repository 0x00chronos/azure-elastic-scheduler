package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func decodePlan(t *testing.T, args ...string) map[string]any {
	t.Helper()
	var out, stderr bytes.Buffer
	if err := run(context.Background(), args, &out, &stderr); err != nil {
		t.Fatal(err)
	}
	var p map[string]any
	if err := json.Unmarshal(out.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	return p
}
func TestCountFlagActivatesPoolAndOverridesYAML(t *testing.T) {
	t.Setenv("AES_TEST_SECRET", "")
	file := fullFile(t)
	p := decodePlan(t, "plan", "--config", file, "--count", "5")
	if p["pool"] != "vm-test" || p["desired_count"] != float64(5) {
		t.Fatal(p)
	}
	names := p["vm_names"].([]any)
	if len(names) != 5 || names[0] != "vm-test-001" || names[4] != "vm-test-005" {
		t.Fatal(names)
	}
	body, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	write(t, file, append(body, []byte("pool:\n  name: workers\n  count: 3\n")...))
	p = decodePlan(t, "plan", "--config", file)
	if p["pool"] != "workers" || p["desired_count"] != float64(3) {
		t.Fatal(p)
	}
	p = decodePlan(t, "plan", "--config", file, "--count", "2", "--pool", "batch")
	if p["pool"] != "batch" || p["desired_count"] != float64(2) {
		t.Fatal(p)
	}
	// Flag overrides must never rewrite YAML or change the subsequent desired count.
	p = decodePlan(t, "plan", "--config", file)
	if p["desired_count"] != float64(3) {
		t.Fatal("flags persisted to config")
	}
}
func TestLegacyPlanRemainsSingle(t *testing.T) {
	p := decodePlan(t, "plan", "--config", fullFile(t))
	if p["vm_name"] != "vm-test" {
		t.Fatal(p)
	}
	if _, ok := p["pool"]; ok {
		t.Fatal("legacy plan silently became pool")
	}
}
func TestPoolFlagsValidateBeforeAnyFileOrAzureAccess(t *testing.T) {
	cases := [][]string{
		{"plan", "--count", "0"}, {"plan", "--count", "-1"}, {"plan", "--count", "101"}, {"plan", "--count", "abc"},
		{"status", "--count", "5"}, {"start", "--count", "2", "--yes"}, {"stop", "--pool", "workers", "--yes"},
		{"plan", "--pool", ""}, {"validate", "--count", "2"},
	}
	for _, args := range cases {
		args = append(args, "--config", "/must-not-read")
		var out, stderr bytes.Buffer
		err := run(context.Background(), args, &out, &stderr)
		if err == nil || strings.Contains(err.Error(), "read config") {
			t.Fatalf("invalid args %v: %v", args, err)
		}
	}
}
func TestPoolStartStopRejectedAndStatusUsesNoCreateFiles(t *testing.T) {
	t.Setenv("AES_TEST_SECRET", "")
	file := fullFile(t)
	body, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	write(t, file, append(body, []byte("pool:\n  name: workers\n  count: 5\n")...))
	for _, command := range []string{"start", "stop"} {
		var out, stderr bytes.Buffer
		err := run(context.Background(), []string{command, "--config", file, "--yes"}, &out, &stderr)
		if err == nil || !strings.Contains(err.Error(), "single-VM") {
			t.Fatal(err)
		}
	}
	// Minimal status YAML with an omitted count is valid and reaches auth only.
	write(t, file, []byte(targetYAML+"  ssh_public_key_file: /missing/pub\n  custom_data_file: /missing/init\npool:\n  name: workers\n"))
	var out, stderr bytes.Buffer
	err = run(context.Background(), []string{"status", "--config", file}, &out, &stderr)
	if err == nil || !strings.Contains(err.Error(), "AES_TEST_SECRET") {
		t.Fatal(err)
	}
}
func TestYAMLZeroCountCannotActAsDefault(t *testing.T) {
	file := fullFile(t)
	body, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	write(t, file, append(body, []byte("pool:\n  count: 0\n")...))
	var out, stderr bytes.Buffer
	if err := run(context.Background(), []string{"plan", "--config", file}, &out, &stderr); err == nil {
		t.Fatal("explicit YAML zero accepted")
	}
	// An explicit valid flag is allowed to override an invalid YAML count.
	p := decodePlan(t, "plan", "--config", file, "--count", "2")
	if p["desired_count"] != float64(2) {
		t.Fatal(p)
	}
}
