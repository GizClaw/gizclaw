package store

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/store/kv"
)

func TestTiKVGCWorkerRunsPeriodicallyAndClosesCleanly(t *testing.T) {
	var runs atomic.Int32
	done := make(chan struct{})
	worker := startTiKVGCWorkerWith(
		func(ctx context.Context) (kv.TiKVGCResult, error) {
			n := runs.Add(1)
			if n == 2 {
				return kv.TiKVGCResult{SkippedLease: true}, nil
			}
			if n == 3 {
				return kv.TiKVGCResult{}, errors.New("transient pd timeout")
			}
			if n == 4 {
				close(done)
			}
			return kv.TiKVGCResult{SafePoint: uint64(100 + n), ResolvedRegions: 84}, nil
		},
		time.Millisecond,
		2*time.Millisecond,
		0,
		time.Second,
	)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("worker completed only %d runs", runs.Load())
	}
	if err := worker.Close(); err != nil {
		t.Fatal(err)
	}
	afterClose := runs.Load()
	time.Sleep(10 * time.Millisecond)
	if runs.Load() != afterClose {
		t.Fatalf("worker continued running after Close: %d -> %d", afterClose, runs.Load())
	}
}

func TestTiKVGCWorkerCancelsBeforeInitialDelay(t *testing.T) {
	var runs atomic.Int32
	worker := startTiKVGCWorkerWith(
		func(context.Context) (kv.TiKVGCResult, error) {
			runs.Add(1)
			return kv.TiKVGCResult{}, nil
		},
		time.Hour,
		time.Hour,
		0,
		time.Second,
	)
	if err := worker.Close(); err != nil {
		t.Fatal(err)
	}
	if runs.Load() != 0 {
		t.Fatalf("worker ran %d times despite immediate cancellation", runs.Load())
	}
}
