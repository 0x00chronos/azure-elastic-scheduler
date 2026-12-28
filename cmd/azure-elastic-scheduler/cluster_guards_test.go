package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
)

func TestNoRetiredVMCLI(t *testing.T) {
	p := newFakeCluster()
	for _, cmd := range []string{"legacy", "start", "stop", "scale"} {
		if _, err := callCluster(t, p, cmd, "--config", "/missing"); err == nil {
			t.Fatalf("retired CLI command is still available: %s", cmd)
		}
	}
	if p.factoryCalls != 0 {
		t.Fatal("retired CLI accessed Azure")
	}
	var out, stderr bytes.Buffer
	if err := runCluster(context.Background(), []string{"--help"}, &out, &stderr); err != nil || strings.Contains(out.String(), "legacy") || strings.Contains(out.String(), "|scale|") {
		t.Fatal("unexpected public CLI help", err, out.String())
	}
	old := filepath.Join(t.TempDir(), "old.yaml")
	write(t, old, []byte("version: 1\nvm:\n  name: old\n"))
	if _, err := callCluster(t, p, "validate", "--config", old); err == nil {
		t.Fatal("v1 config accepted")
	}
}
func TestClusterTargetDoesNotReadCreateFilesAndReadOnlyPolicy(t *testing.T) {
	p := newFakeCluster()
	p.counts["master"] = 1
	p.counts["workers"] = 2
	file := clusterFile(t)
	if err := os.Remove(filepath.Join(filepath.Dir(file), "id.pub")); err != nil {
		t.Fatal(err)
	}
	if _, err := callCluster(t, p, "status", "--config", file); err != nil {
		t.Fatal(err)
	}
	if !p.readOnly {
		t.Fatal("status not read-only")
	}
	if _, err := callCluster(t, p, "destroy", "--config", file, "--dry-run"); err != nil {
		t.Fatal(err)
	}
	if !p.readOnly || len(p.events) != 0 {
		t.Fatal("destroy preview mutated")
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		req, err := runtime.NewRequest(context.Background(), method, "https://management.azure.com/resource")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = (readOnlyARMPolicy{}).Do(req); err == nil {
			t.Fatal("mutating request permitted", method)
		}
	}
}
func TestClusterDestructionManifestStrictJSON(t *testing.T) {
	p := newFakeCluster()
	p.counts["master"] = 1
	file := clusterFile(t)
	path := filepath.Join(t.TempDir(), "plan.json")
	out, err := callCluster(t, p, "destroy", "--config", file, "--dry-run", "--plan-out", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = loadClusterDestroy(path); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{strings.Replace(out, `"version": 1,`, `"version": 1, "version": 1,`, 1), strings.Replace(out, `"cluster":`, `"Cluster":`, 1), strings.Replace(out, `"cluster": "spark-test"`, `"cluster": "different"`, 1), out + "{}"} {
		write(t, path, []byte(raw))
		if _, err = loadClusterDestroy(path); err == nil {
			t.Fatal("ambiguous or tampered manifest accepted")
		}
	}
}
func TestClusterLoggingAndOutputSeparation(t *testing.T) {
	file := clusterFile(t)
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	write(t, file, append(data, []byte("logging:\n  level: error\n  format: json\n")...))
	p := newFakeCluster()
	var out, logs bytes.Buffer
	if err = runClusterWithDeps(context.Background(), []string{"create", "--config", file, "--dry-run", "--log-level", "debug"}, &out, &logs, p.deps()); err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err = json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(logRecords(t, logs.String())) == 0 {
		t.Fatal("logging override not applied")
	}
	for _, args := range [][]string{{"create", "--dry-run", "--config", "/missing/PATH_SECRET_SENTINEL", "--log-format", "json"}, {"plan", "--config", "x", "--workers", "FLAG_SECRET_SENTINEL", "--log-format", "json"}, {"plan", "--config", "x", "--FLAG_SECRET_SENTINEL", "--log-format", "json"}} {
		out.Reset()
		logs.Reset()
		if err = runClusterWithDeps(context.Background(), args, &out, &logs, p.deps()); err == nil {
			t.Fatal("invalid flags accepted")
		}
		if len(logRecords(t, logs.String())) != 1 || strings.Contains(logs.String(), "SECRET_SENTINEL") || out.Len() != 0 {
			t.Fatal("errors not safely redacted")
		}
	}
	logs.Reset()
	err = runClusterWithDeps(context.Background(), []string{"create", "--config", file, "--dry-run", "--log-format", "json"}, clusterFailWriter{}, &logs, p.deps())
	if err == nil || strings.Contains(err.Error()+logs.String(), "OUTPUT_SECRET_SENTINEL") {
		t.Fatal("output leaked error")
	}
}

type clusterFailWriter struct{}

func (clusterFailWriter) Write([]byte) (int, error) { return 0, errors.New("OUTPUT_SECRET_SENTINEL") }
