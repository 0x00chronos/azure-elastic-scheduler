package azurevm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

// Force two actual ARM mutations to overlap before the mock transport completes
// either. Protect the fixture's resource map separately from the overlap gate.
func parallelScaleTransport(t *testing.T, w *scaleWorld, match func(*http.Request) bool) *atomic.Int32 {
	t.Helper()
	var mu sync.Mutex
	var entered atomic.Int32
	gate := make(chan struct{})
	transport := transportFunc(func(r *http.Request) (*http.Response, error) {
		if match(r) {
			if n := entered.Add(1); n <= 2 {
				if n == 2 {
					close(gate)
				}
				select {
				case <-gate:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-time.After(3 * time.Second):
					return nil, errors.New("requests did not overlap")
				}
			}
		}
		mu.Lock()
		defer mu.Unlock()
		return w.do(r)
	})
	svc, err := New(testSubscription, fakeCredential{}, &arm.ClientOptions{ClientOptions: azcore.ClientOptions{Transport: transport, Retry: policy.RetryOptions{MaxRetries: -1}}})
	if err != nil {
		t.Fatal(err)
	}
	w.service = svc
	return &entered
}
func TestParallelScaleCreationJournalsBothWorkers(t *testing.T) {
	w := newScaleWorld(t, 0)
	overlap := parallelScaleTransport(t, w, func(r *http.Request) bool {
		return r.Method == "PUT" && strings.Contains(r.URL.Path, "/networkInterfaces/")
	})
	c := poolConfig(3)
	m := testMaterial(t)
	p := mustScalePlan(t, w, c, m)
	opts := scaleApprove(p)
	opts.Parallelism = 2
	var journalMu sync.Mutex
	var latest ScaleResult
	opts.Record = func(r ScaleResult) error {
		journalMu.Lock()
		defer journalMu.Unlock()
		return json.Unmarshal([]byte(jsonBody(r)), &latest)
	}
	w.hook = func(r *http.Request, _ int) (*http.Response, error, bool) {
		if r.Method == "PUT" {
			journalMu.Lock()
			defer journalMu.Unlock()
			for _, step := range latest.Steps {
				if step.State == "requested" && step.Create != nil && step.Create.OperationID != "" && (strings.EqualFold(step.Create.NICID, r.URL.Path) || strings.EqualFold(step.Create.VMID, r.URL.Path)) {
					return nil, nil, false
				}
			}
			return nil, errors.New("request without durable recovery identity"), true
		}
		return nil, nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := w.service.ExecuteScale(ctx, c, m, p, opts)
	if err != nil || !result.Complete || overlap.Load() != 3 || len(result.Steps) != 3 {
		t.Fatalf("parallel create failed: %+v %v", result, err)
	}
	for _, step := range latest.Steps {
		if step.State != "completed" || step.Create == nil || step.Create.Stage != "arm_succeeded" {
			t.Fatal("missing completed journal step", step)
		}
	}
}

func TestParallelScaleDeletionDrainsBatchBeforeStopping(t *testing.T) {
	for _, failure := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "failure"}[failure], func(t *testing.T) {
			w := newScaleWorld(t, 3)
			overlap := parallelScaleTransport(t, w, func(r *http.Request) bool {
				return r.Method == "DELETE" && strings.Contains(r.URL.Path, "/virtualMachines/")
			})
			c := shrinkConfig(0)
			p := mustScalePlan(t, w, c, config.Material{})
			opts := scaleApprove(p)
			opts.Parallelism = 2
			if failure {
				w.hook = func(r *http.Request, _ int) (*http.Response, error, bool) {
					if r.Method == "DELETE" && strings.HasSuffix(r.URL.Path, "/workers-003") {
						return jsonResponse(r, 409, `{"error":{"code":"Conflict","message":"synthetic"}}`), nil, true
					}
					return nil, nil, false
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			result, err := w.service.ExecuteScale(ctx, c, config.Material{}, p, opts)
			if !failure {
				if err != nil || !result.Complete || overlap.Load() != 3 || len(w.resources) != 0 {
					t.Fatalf("parallel delete failed: %+v %v", result, err)
				}
				for _, step := range result.Steps {
					if step.State != "completed" {
						t.Fatal(step)
					}
				}
			} else {
				if err == nil || result.Complete || result.Recovery == "" || overlap.Load() != 2 || w.vm(1) == nil || w.vm(2) != nil || w.vm(3) == nil {
					t.Fatalf("failure did not settle current batch and retain later VM: %+v %v", result, err)
				}
				for _, step := range result.Steps {
					if strings.Contains(step.ResourceID, "workers-001") && step.State != "not_attempted" {
						t.Fatal(step)
					}
				}
			}
		})
	}
}
