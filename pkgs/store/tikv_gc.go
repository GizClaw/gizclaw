package store

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/store/kv"
)

const (
	defaultTiKVGCInitialDelay = 30 * time.Second
	defaultTiKVGCInitialSpan  = time.Minute
	defaultTiKVGCInterval     = 10 * time.Minute
	defaultTiKVGCJitter       = time.Minute
	// Accommodate legacy safe-point cache propagation (100s) plus lock resolution
	// while staying strictly below DefaultTiKVGCLeaseDuration (5m).
	defaultTiKVGCRunTimeout = 4 * time.Minute
)

// Each registry TiKV root owns one cancellable MVCC GC worker alongside its
// expiry worker. Physical Storage must outlive Stores.
type tiKVGCWorker struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func startTiKVGCWorker(root *kv.TiKV) *tiKVGCWorker {
	initialDelay := defaultTiKVGCInitialDelay
	if defaultTiKVGCInitialSpan > 0 {
		initialDelay += time.Duration(rand.Int64N(int64(defaultTiKVGCInitialSpan)))
	}
	return startTiKVGCWorkerWith(
		func(ctx context.Context) (kv.TiKVGCResult, error) {
			return root.AdvanceGCSafePoint(ctx, kv.TiKVGCOptions{})
		},
		initialDelay,
		defaultTiKVGCInterval,
		defaultTiKVGCJitter,
		defaultTiKVGCRunTimeout,
	)
}

func startTiKVGCWorkerWith(
	runPass func(context.Context) (kv.TiKVGCResult, error),
	initialDelay time.Duration,
	interval time.Duration,
	jitter time.Duration,
	runTimeout time.Duration,
) *tiKVGCWorker {
	ctx, cancel := context.WithCancel(context.Background())
	worker := &tiKVGCWorker{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(worker.done)
		delay := initialDelay
		for {
			if delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			if ctx.Err() != nil {
				return
			}
			run, cancelRun := context.WithTimeout(ctx, runTimeout)
			res, err := runPass(run)
			cancelRun()
			if err != nil {
				if ctx.Err() == nil {
					slog.Error("store: TiKV MVCC GC failed", "error", err)
				}
			} else if !res.SkippedLease {
				slog.Info("store: TiKV MVCC GC safe point updated",
					"safe_point", res.SafePoint,
					"previous_saved", res.PreviousSaved,
					"resolved_regions", res.ResolvedRegions)
			}
			delay = jitteredGCDelay(interval, jitter)
		}
	}()
	return worker
}

func jitteredGCDelay(interval, jitter time.Duration) time.Duration {
	if jitter <= 0 {
		return interval
	}
	offset := time.Duration(rand.Int64N(int64(2*jitter+1))) - jitter
	return max(time.Millisecond, interval+offset)
}

func (w *tiKVGCWorker) Close() error { w.cancel(); <-w.done; return nil }
