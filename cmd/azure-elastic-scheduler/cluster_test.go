package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/azurevm"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"golang.org/x/crypto/ssh"
)

const clusterYAML = `version: 2
name: spark-test
azure:
  subscription_id: 11111111-1111-4111-8111-111111111111
  resource_group: rg-test
  location: eastus
  cloud: public
auth:
  type: azure_cli
network:
  subnet_id: /subscriptions/11111111-1111-4111-8111-111111111111/resourceGroups/rg-net/providers/Microsoft.Network/virtualNetworks/vnet/subnets/private
master:
  private_ip: 10.20.1.10
  vm: &vm
    size: Standard_D2s_v5
    admin_username: azureuser
    ssh_public_key_file: id.pub
    image_id: /subscriptions/11111111-1111-4111-8111-111111111111/resourceGroups/rg-images/providers/Microsoft.Compute/images/linux
    os_disk:
      size_gib: 64
      sku: Premium_LRS
    init_script: |
      #!/bin/sh
      echo PLAN_SECRET_TEST
workers:
  count: 2
  vm:
    <<: *vm
    init_script: |
      #!/bin/sh
      echo {{MASTER_URL}} PLAN_SECRET_TEST
`

func clusterFile(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "id.pub"), ssh.MarshalAuthorizedKey(key))
	p := filepath.Join(dir, "cluster.yaml")
	write(t, p, []byte(clusterYAML))
	return p
}

type fakeCluster struct {
	counts         map[string]int
	events         []string
	workerMaterial string
	failRole       string
	factoryCalls   int
	parallelism    []int
	readOnly       bool
}

func newFakeCluster() *fakeCluster { return &fakeCluster{counts: map[string]int{}} }
func (f *fakeCluster) deps() clusterDeps {
	return clusterDeps{newService: func(_ config.Config, _ *slog.Logger, ro bool) (clusterProvider, error) {
		f.factoryCalls++
		f.readOnly = ro
		return f, nil
	}}
}
func (f *fakeCluster) PlanScale(_ context.Context, c config.Config, m config.Material) (azurevm.ScalePlan, error) {
	n := f.counts[c.ClusterRole]
	p := azurevm.ScalePlan{Version: 1, Cloud: c.Azure.Cloud, SubscriptionID: c.Azure.SubscriptionID, ResourceGroup: c.Azure.ResourceGroup, Pool: c.PoolName(), DesiredCount: c.PoolCount(), ObservedCount: n, Keep: []azurevm.VMIdentity{}, Create: []string{}, Delete: []azurevm.DeleteTarget{}}
	p.SpecDigest, _ = azurevm.ConfigSpecDigest(c, m)
	for i := 1; i <= n; i++ {
		v := azurevm.VMIdentity{Name: c.SlotName(i), ID: fmt.Sprintf("/fake/%s", c.SlotName(i)), UniqueID: fmt.Sprintf("id-%d", i), Operation: "op", Slot: i, Cluster: c.ClusterName, Role: c.ClusterRole}
		if i <= c.PoolCount() {
			p.Keep = append(p.Keep, v)
		} else {
			p.Delete = append(p.Delete, azurevm.DeleteTarget{VM: v})
		}
	}
	for i := n + 1; i <= c.PoolCount(); i++ {
		p.Create = append(p.Create, c.SlotName(i))
	}
	if err := p.Seal(); err != nil {
		return p, err
	}
	return p, nil
}
func (f *fakeCluster) ExecuteScale(ctx context.Context, c config.Config, m config.Material, p azurevm.ScalePlan, o azurevm.ScaleApplyOptions) (azurevm.ScaleResult, error) {
	f.parallelism = append(f.parallelism, o.Parallelism)
	if f.readOnly {
		return azurevm.ScaleResult{}, errors.New("read-only execution attempted")
	}
	check, _ := f.PlanScale(ctx, c, m)
	if check.Digest != p.Digest {
		return azurevm.ScaleResult{}, errors.New("fake drift")
	}
	if !o.Yes || !o.AcknowledgeSingleWriter || o.ConfirmDelete != p.Digest || o.Record == nil {
		return azurevm.ScaleResult{}, errors.New("confirmation/persistence omitted")
	}
	r := azurevm.ScaleResult{Pool: c.PoolName(), PlanDigest: p.Digest}
	if len(p.Create) > 0 || len(p.Delete) > 0 {
		r.MutationStarted = true
	}
	if err := o.Record(r); err != nil {
		return r, err
	}
	if f.failRole == c.ClusterRole {
		return r, errors.New("synthetic failure")
	}
	if len(p.Create) > 0 {
		f.events = append(f.events, "create "+c.ClusterRole)
		if c.ClusterRole == "workers" {
			f.workerMaterial = m.CustomDataBase64
		}
	}
	if len(p.Delete) > 0 {
		if !o.AcknowledgeNoDrain {
			return r, errors.New("missing no-drain acknowledgment")
		}
		f.events = append(f.events, "delete "+c.ClusterRole)
	}
	f.counts[c.ClusterRole] = c.PoolCount()
	r.Complete = true
	return r, o.Record(r)
}
func (f *fakeCluster) PoolStatus(_ context.Context, c config.Config) (azurevm.PoolStatusResult, error) {
	n := f.counts[c.ClusterRole]
	return azurevm.PoolStatusResult{Pool: c.PoolName(), ListComplete: true, Summary: azurevm.PoolSummary{Total: &n, KnownTotal: n, Running: n}}, nil
}
func (f *fakeCluster) PoolMemberIPv4(_ context.Context, c config.Config, name string) (string, error) {
	if f.counts[c.ClusterRole] != 1 || name != c.SlotName(1) {
		return "", errors.New("unowned IP")
	}
	return "10.20.1.10", nil
}
func callCluster(t *testing.T, p *fakeCluster, args ...string) (string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := runClusterWithDeps(context.Background(), args, &stdout, &stderr, p.deps())
	if strings.Contains(stdout.String()+stderr.String(), "PLAN_SECRET_TEST") || strings.Contains(stdout.String()+stderr.String(), "ssh-ed25519") {
		t.Fatal("script or SSH material leaked")
	}
	return stdout.String(), err
}
func TestClusterDryRunCreateAndManualDestroy(t *testing.T) {
	p := newFakeCluster()
	file := clusterFile(t)
	state := filepath.Join(t.TempDir(), "state")
	base := []string{"--config", file, "--state-dir", state}
	invoke := func(cmd string, rest ...string) (string, error) {
		return callCluster(t, p, append(append([]string{cmd}, base...), rest...)...)
	}
	if _, err := invoke("validate"); err != nil {
		t.Fatal(err)
	}
	out, err := invoke("create", "--dry-run", "--workers", "3")
	if err != nil || p.factoryCalls != 0 || !strings.Contains(out, "\"total_vms\": 4") || !strings.Contains(out, "10.20.1.10") {
		t.Fatalf("offline preview incorrect: %v %s", err, out)
	}
	if _, err = os.Stat(state); !os.IsNotExist(err) {
		t.Fatal("dry-run created state")
	}
	if _, err = invoke("create", "--yes"); err == nil || p.factoryCalls != 0 {
		t.Fatal("create missing explicit writer confirmation accepted")
	}
	out, err = invoke("create", "--yes", "--ack-single-writer")
	if err != nil {
		t.Fatal(err, out)
	}
	if strings.Join(p.events, ",") != "create master,create workers" {
		t.Fatal(p.events)
	}
	raw, err := base64.StdEncoding.DecodeString(p.workerMaterial)
	if err != nil || !strings.Contains(string(raw), "spark://10.20.1.10:7077") || strings.Contains(string(raw), "{{MASTER_URL}}") {
		t.Fatal("master URL not injected")
	}
	// Repeating create does not create new or modify existing slots.
	if _, err = invoke("create", "--yes", "--ack-single-writer"); err != nil || len(p.events) != 2 {
		t.Fatal("repeat creation", err, p.events)
	}
	if _, err = invoke("create", "--yes", "--ack-single-writer", "--workers", "1"); err == nil || len(p.events) != 2 {
		t.Fatal("create silently shrank")
	}
	out, err = invoke("status", "-o", "json")
	if err != nil || !strings.Contains(out, "\"total\": 3") || !strings.Contains(out, "spark://10.20.1.10:7077") {
		t.Fatal("bad status", out, err)
	}
	planFile := filepath.Join(t.TempDir(), "destroy.json")
	out, err = invoke("destroy", "--dry-run", "--plan-out", planFile)
	if err != nil || len(p.events) != 2 {
		t.Fatal("destroy preview mutated", err)
	}
	var plan clusterDestroyPlan
	if err = json.Unmarshal([]byte(out), &plan); err != nil || plan.Digest == "" {
		t.Fatal("no combined manifest", err)
	}
	if _, err = invoke("destroy", "--apply-plan", planFile, "--yes", "--ack-single-writer", "--confirm-delete", plan.Digest); err == nil || len(p.events) != 2 {
		t.Fatal("destroy allowed without drain ack")
	}
	if _, err = invoke("destroy", "--apply-plan", planFile, "--dry-run"); err != nil || len(p.events) != 2 {
		t.Fatal("apply preview mutated", err)
	}
	if _, err = invoke("destroy", "--apply-plan", planFile, "--yes", "--ack-single-writer", "--ack-no-drain", "--confirm-delete", "wrong"); err == nil || len(p.events) != 2 {
		t.Fatal("wrong digest accepted")
	}
	out, err = invoke("destroy", "--apply-plan", planFile, "--yes", "--ack-single-writer", "--ack-no-drain", "--confirm-delete", plan.Digest)
	if err != nil {
		t.Fatal(err, out)
	}
	if strings.Join(p.events, ",") != "create master,create workers,delete workers,delete master" || p.counts["master"] != 0 || p.counts["workers"] != 0 {
		t.Fatal("incorrect deletion order or leftovers", p.events)
	}
}
func TestClusterRejectsWorkerOnlyAndDriftBeforeWrites(t *testing.T) {
	file := clusterFile(t)
	state := filepath.Join(t.TempDir(), "state")
	p := newFakeCluster()
	p.counts["workers"] = 1
	if _, err := callCluster(t, p, "create", "--config", file, "--state-dir", state, "--yes", "--ack-single-writer"); err == nil || len(p.events) != 0 {
		t.Fatal("worker-only cluster accepted")
	}
	p.counts["master"] = 1
	planFile := filepath.Join(t.TempDir(), "destroy.json")
	out, err := callCluster(t, p, "destroy", "--config", file, "--dry-run", "--plan-out", planFile)
	if err != nil {
		t.Fatal(err)
	}
	var plan clusterDestroyPlan
	if err = json.Unmarshal([]byte(out), &plan); err != nil {
		t.Fatal(err)
	}
	p.counts["workers"] = 2
	if _, err = callCluster(t, p, "destroy", "--config", file, "--state-dir", state, "--apply-plan", planFile, "--yes", "--ack-no-drain", "--ack-single-writer", "--confirm-delete", plan.Digest); err == nil || len(p.events) != 0 {
		t.Fatal("stale destroy manifest reached mutation")
	}
}
func TestClusterPartialFailureRetainsRecoveryAndSkipsMasterDeletion(t *testing.T) {
	p := newFakeCluster()
	p.counts["master"] = 1
	p.counts["workers"] = 2
	p.failRole = "workers"
	file := clusterFile(t)
	state := filepath.Join(t.TempDir(), "state")
	planFile := filepath.Join(t.TempDir(), "destroy.json")
	out, err := callCluster(t, p, "destroy", "--config", file, "--dry-run", "--plan-out", planFile)
	if err != nil {
		t.Fatal(err)
	}
	var plan clusterDestroyPlan
	if err = json.Unmarshal([]byte(out), &plan); err != nil {
		t.Fatal(err)
	}
	if _, err = callCluster(t, p, "destroy", "--config", file, "--state-dir", state, "--apply-plan", planFile, "--yes", "--ack-no-drain", "--ack-single-writer", "--confirm-delete", plan.Digest); err == nil || p.counts["master"] != 1 {
		t.Fatal("worker failure triggered Master deletion")
	}
	files, err := filepath.Glob(filepath.Join(state, "*.pending.json"))
	if err != nil || len(files) != 1 {
		t.Fatal("missing pending recovery journal", files, err)
	}
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestClusterMarketplaceImageDryRun(t *testing.T) {
	file := clusterFile(t)
	raw := strings.Replace(clusterYAML, "image_id: /subscriptions/11111111-1111-4111-8111-111111111111/resourceGroups/rg-images/providers/Microsoft.Compute/images/linux", "image_reference:\n      publisher: debian\n      offer: debian-13\n      sku: 13-gen2\n      version: latest", 1)
	write(t, file, []byte(raw))
	p := newFakeCluster()
	if _, err := callCluster(t, p, "validate", "--config", file); err != nil {
		t.Fatal(err)
	}
	out, err := callCluster(t, p, "create", "--config", file, "--dry-run", "--workers", "2")
	if err != nil || p.factoryCalls != 0 || strings.Count(out, `"publisher": "debian"`) != 2 || strings.Contains(out, `"image_id"`) {
		t.Fatalf("bad platform image dry-run: %v %s", err, out)
	}
}

// The single distributed template must stay valid for the documented local
// layout, without using Azure or requiring a real private key or SAS.
func TestStandardClusterTemplate(t *testing.T) {
	dir := t.TempDir()
	template, err := os.ReadFile("../../cluster.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "cluster.yaml")
	write(t, path, template)
	for _, sub := range []string{"conf/ssh", "conf/spark"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "conf/ssh/id_ed25519.pub"), ssh.MarshalAuthorizedKey(key))
	sample, err := os.ReadFile("../../conf/spark.example/spark-defaults.conf")
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "conf/spark/spark-defaults.conf"), sample)
	provider := newFakeCluster()
	if _, err := callCluster(t, provider, "validate", "--config", path); err != nil {
		t.Fatal(err)
	}
	out, err := callCluster(t, provider, "create", "--config", path, "--workers", "2", "--dry-run")
	if err != nil || provider.factoryCalls != 0 || !strings.Contains(out, `"total_vms": 3`) ||
		!strings.Contains(out, `"spark_runtime_setup": true`) {
		t.Fatalf("template offline plan failed: %v %s", err, out)
	}
}

func TestWorkerParallelismCLI(t *testing.T) {
	f := newFakeCluster()
	file := clusterFile(t)
	state := filepath.Join(t.TempDir(), "state")
	for _, arg := range []string{"0", "21"} {
		if _, err := callCluster(t, f, "create", "--config", file, "--parallelism", arg, "--yes", "--ack-single-writer"); err == nil || f.factoryCalls != 0 {
			t.Fatal("invalid parallelism accepted", arg, err)
		}
	}
	if _, err := callCluster(t, f, "create", "--config", file, "--state-dir", state, "--parallelism", "7", "--yes", "--ack-single-writer"); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(f.parallelism) != "[1 7]" {
		t.Fatal(f.parallelism)
	}
	var out, logs bytes.Buffer
	deps := f.deps()
	deps.confirmInput = strings.NewReader("spark-test\n")
	if err := runClusterWithDeps(context.Background(), []string{"destroy", "--config", file, "--state-dir", state, "--parallelism", "4", "--execute", "--yes", "--ack-single-writer", "--ack-no-drain"}, &out, &logs, deps); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(f.parallelism) != "[1 7 4 1]" {
		t.Fatal(f.parallelism)
	}
}
