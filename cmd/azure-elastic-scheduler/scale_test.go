package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/azurevm"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
)

func sampleScalePlan(t *testing.T) azurevm.ScalePlan {
	t.Helper()
	p := azurevm.ScalePlan{Version: 1, Cloud: "public", SubscriptionID: "11111111-1111-4111-8111-111111111111", ResourceGroup: "rg-test", Pool: "workers", DesiredCount: 0, SpecDigest: strings.Repeat("a", 64), Keep: []azurevm.VMIdentity{}, Create: []string{}, Delete: []azurevm.DeleteTarget{}, Warnings: []string{"test-only manifest"}}
	if err := p.Seal(); err != nil {
		t.Fatal(err)
	}
	return p
}
func scaleConfigFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "target.yaml")
	write(t, p, []byte(targetYAML+"pool:\n  name: workers\n  count: 0\n"))
	return p
}
func TestScalePlanStrictJSONAndDigest(t *testing.T) {
	p := sampleScalePlan(t)
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "plan.json")
	if err := saveExclusiveJSON(file, p); err != nil {
		t.Fatal(err)
	}
	got, err := loadScalePlan(file)
	if err != nil || got.Digest != p.Digest {
		t.Fatalf("load: %v %+v", err, got)
	}
	if err := saveExclusiveJSON(file, p); err == nil {
		t.Fatal("overwrote reviewed plan")
	}
	stat, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if stat.Mode().Perm() != 0600 {
		t.Fatal(stat.Mode())
	}
	invalid := []string{
		strings.Replace(string(data), `"desired_count":0`, `"desired_count":5,"desired_count":0`, 1),
		strings.Replace(string(data), `"sha256":`, `"SHA256":`, 1),
		strings.Replace(string(data), `"sha256":`, `"ſha256":`, 1),
		strings.Replace(string(data), `"version":1`, `"version":1,"version":1`, 1),
		strings.Replace(string(data), `"desired_count":0`, `"desired_count":1.5`, 1),
		strings.Replace(string(data), `"desired_count":0`, `"desired_count":5`, 1),
		strings.Replace(string(data), `"version":1`, `"unknown":true,"version":1`, 1),
		string(data) + ` {}`,
		`null`,
	}
	for i, bad := range invalid {
		write(t, file, []byte(bad))
		if _, err := loadScalePlan(file); err == nil {
			t.Fatalf("accepted ambiguous plan case %d", i)
		}
	}
}
func TestScaleArgumentsRejectBeforeAzureOrFileAccess(t *testing.T) {
	cases := [][]string{
		{"scale"}, {"scale", "--plan-out", "p", "--apply-plan", "q"},
		{"scale", "--plan-out", "p", "--count", "-1"}, {"scale", "--plan-out", "p", "--count", "101"},
		{"scale", "--plan-out", "p", "--yes"}, {"scale", "--plan-out", "p", "--ack-no-drain"},
		{"scale", "--apply-plan", "q"}, {"scale", "--apply-plan", "q", "--yes", "--count", "3"},
		{"create", "--yes", "--count", "0"}, {"plan", "--confirm-delete", "x"}, {"status", "--apply-plan", "q"},
	}
	for _, args := range cases {
		args = append(args, "--config", "/must-not-read")
		var out, stderr bytes.Buffer
		err := run(context.Background(), args, &out, &stderr)
		if err == nil || strings.Contains(err.Error(), "read config") {
			t.Fatalf("args %v error %v", args, err)
		}
	}
}
func TestScaleApplyApprovalsAndMinimalShrinkDoNotReadCreateFiles(t *testing.T) {
	t.Setenv("AES_TEST_SECRET", "")
	file := scaleConfigFile(t)
	p := sampleScalePlan(t)
	p.Delete = []azurevm.DeleteTarget{{VM: azurevm.VMIdentity{Name: "workers-001"}}}
	if err := p.Seal(); err != nil {
		t.Fatal(err)
	}
	planFile := filepath.Join(t.TempDir(), "plan.json")
	if err := saveExclusiveJSON(planFile, p); err != nil {
		t.Fatal(err)
	}
	base := []string{"scale", "--config", file, "--apply-plan", planFile, "--yes"}
	cases := []struct {
		extra []string
		want  string
	}{
		{nil, "ack-single-writer"},
		{[]string{"--ack-single-writer"}, "confirm-delete"},
		{[]string{"--ack-single-writer", "--ack-no-drain", "--confirm-delete", "wrong"}, "confirm-delete"},
		{[]string{"--ack-single-writer", "--ack-no-drain", "--confirm-delete", p.Digest}, "AES_TEST_SECRET"},
		{[]string{"--ack-single-writer", "--pool", "different"}, "selected pool"},
	}
	for _, tc := range cases {
		var out, stderr bytes.Buffer
		args := append(append([]string{}, base...), tc.extra...)
		err := run(context.Background(), args, &out, &stderr)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%v: %v", tc.extra, err)
		}
	}
}
func TestOperationStateLockAndRecoveryAreScopeBound(t *testing.T) {
	c := config.Config{Azure: config.Azure{Cloud: "public", SubscriptionID: "11111111-1111-4111-8111-111111111111", ResourceGroup: "RG-Test"}, VM: config.VM{Name: "one"}}
	dir := t.TempDir()
	state, err := newOperationState(c, dir)
	if err != nil {
		t.Fatal(err)
	}
	release, err := state.acquire()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	c.VM.Name = "other"
	c.Azure.ResourceGroup = "rg-test"
	other, _ := newOperationState(c, dir)
	if state.key != other.key {
		t.Fatal("single/pool or case variants bypass RG lock")
	}
	if unlock, err := other.acquire(); err == nil {
		unlock()
		t.Fatal("concurrent operation lock accepted")
	}
	p := sampleScalePlan(t)
	if err := state.begin(p); err != nil {
		t.Fatal(err)
	}
	result := azurevm.ScaleResult{PlanDigest: p.Digest, Pool: p.Pool, MutationStarted: true, Steps: []azurevm.ScaleStep{{Action: "delete_vm", State: "requested", ResourceID: "/exact-id"}}}
	if err := state.record(p, result); err != nil {
		t.Fatal(err)
	}
	if err := state.finish(result); err != nil {
		t.Fatal(err)
	}
	release()
	if unlock, err := state.acquire(); err == nil {
		unlock()
		t.Fatal("pending recovery did not block mutation")
	}
	data, err := os.ReadFile(state.pending)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("/exact-id")) || !bytes.Contains(data, []byte(p.Digest)) {
		t.Fatal("recovery evidence missing")
	}
	// Only the operator may reconcile and clear a failed record. A completed record
	// is archived by the successful workflow, not silently discarded.
	result.Complete = true
	if err := state.record(p, result); err != nil {
		t.Fatal(err)
	}
	if err := state.finish(result); err != nil {
		t.Fatal(err)
	}
	if err := state.checkPending(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".completed.json") {
			found = true
		}
	}
	if !found {
		t.Fatal("completed journal was not archived")
	}
}
func TestOperationStateDefaultsUsePersistentStateNotCache(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", base)
	state, err := newOperationState(config.Config{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if state.dir != filepath.Join(base, "azure-elastic-scheduler") {
		t.Fatal(state.dir)
	}
	t.Setenv("XDG_STATE_HOME", "relative")
	if _, err := newOperationState(config.Config{}, ""); err == nil {
		t.Fatal("relative default state accepted")
	}
}
func TestPreMutationFailureCanRemoveOwnEmptyJournal(t *testing.T) {
	state, _ := newOperationState(config.Config{}, t.TempDir())
	release, err := state.acquire()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := state.begin(sampleScalePlan(t)); err != nil {
		t.Fatal(err)
	}
	if err := state.finish(azurevm.ScaleResult{}); err != nil {
		t.Fatal(err)
	}
	if err := state.checkPending(); err != nil {
		t.Fatal(err)
	}
}
