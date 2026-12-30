package main

import (
	"bytes"
	"context"
	"errors"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

type fixtureGuest struct {
	runtime, conf map[string]string
	events        []string
	started       map[string]bool
	fail          string
}

func (f *fixtureGuest) Run(_ context.Context, n sparkNode, cmd, input string) ([]byte, error) {
	switch {
	case strings.Contains(cmd, "cat /var/lib/spark-bootstrap/runtime"):
		return []byte(f.runtime[n.Name]), nil
	case strings.Contains(cmd, "cat /var/lib/spark-bootstrap/config"):
		return []byte(f.conf[n.Name]), nil
	case strings.Contains(cmd, "printf '%s' \"$HOME\""):
		return []byte("/home/azureuser"), nil
	case strings.Contains(cmd, "/json/"):
		if !f.started["master"] {
			return nil, errors.New("not yet")
		}
		if !f.started["worker"] {
			return []byte(`{"status":"ALIVE","workers":[]}`), nil
		}
		return []byte(`{"status":"ALIVE","workers":[{"host":"10.20.1.11","state":"ALIVE"}]}`), nil
	case strings.Contains(input, "JAVA_URL="):
		f.events = append(f.events, "install "+n.Name)
		f.runtime[n.Name] = "java spark spark"
	case strings.Contains(input, "CONF_STAGE="):
		if f.fail == n.Name {
			return nil, errors.New("config failed")
		}
		f.events = append(f.events, "configure "+n.Name)
		f.conf[n.Name] = "config"
	case strings.Contains(input, "start-master.sh") || strings.Contains(input, "start-worker.sh"):
		f.events = append(f.events, "start "+n.Name)
		f.started[n.Name] = true
	}
	return nil, nil
}
func (f *fixtureGuest) Copy(_ context.Context, n sparkNode, _ []string, _ string) error {
	f.events = append(f.events, "scp "+n.Name)
	return nil
}
func TestSparkStages(t *testing.T) {
	f := &fixtureGuest{runtime: map[string]string{}, conf: map[string]string{}, started: map[string]bool{}}
	nodes := []sparkNode{{Name: "master", IP: "10.20.1.10"}, {Name: "worker", IP: "10.20.1.11"}}
	in := &config.SparkInputs{JavaSHA: "java", SparkSHA: "spark", JavaURL: "https://blob.invalid/java", SparkURL: "https://blob.invalid/spark"}
	l := slog.New(slog.NewTextHandler(io.Discard, nil))
	run := func(s string) error { return setupSpark(context.Background(), f, nodes, in, "config", s, l, 1) }
	if err := run("configure"); err == nil || len(f.events) != 0 {
		t.Fatal("configure skipped install")
	}
	if err := run("install"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.events, ","); got != "install master,install worker" {
		t.Fatal(got)
	}
	if err := run("start"); err == nil {
		t.Fatal("started without configs")
	}
	if err := run("configure"); err != nil {
		t.Fatal(err)
	}
	if err := run("start"); err != nil {
		t.Fatal(err)
	}
	if err := run("verify"); err != nil {
		t.Fatal(err)
	}
	want := "install master,install worker,scp master,configure master,scp worker,configure worker,start master,start worker"
	if strings.Join(f.events, ",") != want {
		t.Fatal(f.events)
	}
	if err := run("create"); err != nil || strings.Join(f.events, ",") != want {
		t.Fatal("repeat mutated ready cluster", err)
	}
}
func TestDestroyExecuteConfirmation(t *testing.T) {
	p := newFakeCluster()
	p.counts["master"] = 1
	p.counts["workers"] = 2
	file := clusterFile(t)
	state := filepath.Join(t.TempDir(), "state")
	args := []string{"destroy", "--config", file, "--state-dir", state, "--execute", "--yes", "--ack-single-writer", "--ack-no-drain"}
	run := func(input string) error {
		deps := p.deps()
		deps.confirmInput = strings.NewReader(input)
		var out, stderr bytes.Buffer
		return runClusterWithDeps(context.Background(), args, &out, &stderr, deps)
	}
	if err := run("wrong\n"); err == nil || len(p.events) != 0 {
		t.Fatal("deletion without confirmation")
	}
	if err := run("spark-test\n"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(p.events, ",") != "delete workers,delete master" {
		t.Fatal(p.events)
	}
}

func TestSparkStopsBeforeStartOnConfigFailure(t *testing.T) {
	f := &fixtureGuest{runtime: map[string]string{}, conf: map[string]string{}, started: map[string]bool{}, fail: "worker"}
	nodes := []sparkNode{{Name: "master", IP: "10.20.1.10"}, {Name: "worker", IP: "10.20.1.11"}}
	in := &config.SparkInputs{JavaSHA: "java", SparkSHA: "spark", JavaURL: "https://blob.invalid/java", SparkURL: "https://blob.invalid/spark"}
	l := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := setupSpark(context.Background(), f, nodes, in, "config", "create", l, 1); err == nil || len(f.started) != 0 {
		t.Fatal("guest setup continued after config failure", err)
	}
}
