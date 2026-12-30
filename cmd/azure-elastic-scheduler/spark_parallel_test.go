package main

import (
	"context"
	"errors"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

type guestGate struct {
	arrived int
	ready   chan struct{}
}
type parallelGuestFixture struct {
	mu    sync.Mutex
	base  *fixtureGuest
	gates map[string]*guestGate
}

func (f *parallelGuestFixture) Run(ctx context.Context, n sparkNode, cmd, input string) ([]byte, error) {
	phase := ""
	switch {
	case strings.Contains(input, "JAVA_URL="):
		phase = "install"

	case strings.Contains(input, "CONF_STAGE="):
		phase = "configure"

	case strings.Contains(input, "start-worker.sh"):
		phase = "start"
	}
	if n.Name != "master" && phase != "" {
		f.mu.Lock()
		masterDone := false
		switch phase {
		case "install":
			masterDone = f.base.runtime["master"] != ""
		case "configure":
			masterDone = f.base.conf["master"] != ""
		case "start":
			masterDone = f.base.started["master"]
		}
		if !masterDone {
			f.mu.Unlock()
			return nil, errors.New("worker run before master")
		}
		g := f.gates[phase]
		if g == nil {
			g = &guestGate{ready: make(chan struct{})}
			f.gates[phase] = g
		}
		g.arrived++
		if g.arrived == 2 {
			close(g.ready)
		}
		f.mu.Unlock()
		select {
		case <-g.ready:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
			return nil, errors.New("workers did not overlap")
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.Contains(cmd, "/json/") {
		if !f.base.started["master"] {
			return nil, errors.New("not ready")
		}
		if !f.base.started["worker"] || !f.base.started["worker2"] {
			return []byte(`{"status":"ALIVE","workers":[]}`), nil
		}
		return []byte(`{"status":"ALIVE","workers":[{"host":"10.20.1.11","state":"ALIVE"},{"host":"10.20.1.12","state":"ALIVE"}]}`), nil
	}
	return f.base.Run(ctx, n, cmd, input)
}
func (f *parallelGuestFixture) Copy(ctx context.Context, n sparkNode, files []string, dest string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.base.Copy(ctx, n, files, dest)
}

func TestSparkWorkerStagesParallelAndMasterBarrier(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "failed_config"}[fail], func(t *testing.T) {
			base := &fixtureGuest{runtime: map[string]string{}, conf: map[string]string{}, started: map[string]bool{}}
			if fail {
				base.fail = "worker"
			}
			f := &parallelGuestFixture{base: base, gates: map[string]*guestGate{}}
			nodes := []sparkNode{{Name: "master", IP: "10.20.1.10"}, {Name: "worker", IP: "10.20.1.11"}, {Name: "worker2", IP: "10.20.1.12"}}
			in := &config.SparkInputs{JavaSHA: "java", SparkSHA: "spark", JavaURL: "https://blob.invalid/java", SparkURL: "https://blob.invalid/spark"}
			l := slog.New(slog.NewTextHandler(io.Discard, nil))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := setupSpark(ctx, f, nodes, in, "config", "create", l, 2)
			if fail {
				if err == nil || len(base.started) != 0 || (f.gates["configure"] == nil || f.gates["configure"].arrived != 2) {
					t.Fatal(err, base.started, f.gates)
				}
				return
			}
			if err != nil || len(base.started) != 3 {
				t.Fatal(err, base.events)
			}
			for _, phase := range []string{"install", "configure", "start"} {
				if f.gates[phase] == nil || f.gates[phase].arrived != 2 {
					t.Fatal("not parallel", phase)
				}
			}
		})
	}
}
