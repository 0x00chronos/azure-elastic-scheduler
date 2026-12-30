package batch

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestBoundedBatchAwaitsActiveAndStopsAfterFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var started, done atomic.Int32
	gate := make(chan struct{})
	bad := errors.New("synthetic failure")
	err := Run(ctx, 5, 2, func(i int) error {
		if started.Add(1) == 2 {
			close(gate)
		}
		defer done.Add(1)
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
		if i == 0 {
			return bad
		}
		return nil
	})
	if !errors.Is(err, bad) || started.Load() != 2 || done.Load() != 2 {
		t.Fatalf("batch did not stop and drain: %v, %d/%d", err, started.Load(), done.Load())
	}
}
func TestSerialAndInvalid(t *testing.T) {
	next := 0
	if err := Run(context.Background(), 4, 1, func(i int) error {
		if i != next {
			t.Fatal(i, next)
		}
		next++
		return nil
	}); err != nil || next != 4 {
		t.Fatal(err, next)
	}
	if err := Run(context.Background(), 1, Max+1, func(int) error { t.Fatal("invalid limit ran"); return nil }); err == nil {
		t.Fatal("invalid limit accepted")
	}
}
