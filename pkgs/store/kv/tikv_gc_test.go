package kv

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tikv/client-go/v2/oracle"
	"github.com/tikv/client-go/v2/tikv"
)

func TestTiKVGCLeaseEncoding(t *testing.T) {
	lease := tiKVGCLease{expiresAtMillis: 1797592000123, owner: "server-sh-01"}
	decoded, ok := decodeTiKVGCLease(lease.encode())
	if !ok || decoded != lease {
		t.Fatalf("lease roundtrip = %+v (%v)", decoded, ok)
	}
	for _, raw := range [][]byte{nil, {}, {2, 0, 0, 0, 0, 0, 0, 0, 0}, {1, 0, 1}} {
		if _, ok := decodeTiKVGCLease(raw); ok {
			t.Fatalf("accepted malformed lease %x", raw)
		}
	}
}

func TestAdvanceGCSafePointLifecycle(t *testing.T) {
	nowMillis := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).UnixMilli()
	expectedSafePoint := oracle.ComposeTS(nowMillis-DefaultTiKVGCLifetime.Milliseconds(), 0)

	var order []string
	var released bool
	ops := tiKVGCOps{
		getPhysicalMillis: func(context.Context) (int64, error) {
			order = append(order, "ts")
			return nowMillis, nil
		},
		acquireLease: func(_ context.Context, gotNow int64, gotLease time.Duration, owner string) (bool, error) {
			order = append(order, "lease")
			if gotNow != nowMillis || gotLease != DefaultTiKVGCLeaseDuration || owner != "node-a" {
				t.Fatalf("lease args = now:%d lease:%s owner:%q", gotNow, gotLease, owner)
			}
			return true, nil
		},
		releaseLease: func(context.Context, string) { released = true },
		advanceTxnSafePoint: func(_ context.Context, target uint64) (txnSafePointResult, error) {
			order = append(order, "txn-sp")
			if target != expectedSafePoint {
				t.Fatalf("target=%d want=%d", target, expectedSafePoint)
			}
			return txnSafePointResult{safePoint: target, previous: 123}, nil
		},
		waitPropagation: func(_ context.Context, d time.Duration) error {
			order = append(order, "wait")
			if d != DefaultTiKVGCPropagationWait {
				t.Fatalf("wait=%s want=%s", d, DefaultTiKVGCPropagationWait)
			}
			return nil
		},
		resolveLocks: func(_ context.Context, sp uint64) (int, error) {
			order = append(order, "resolve")
			if sp != expectedSafePoint {
				t.Fatalf("resolve sp=%d want=%d", sp, expectedSafePoint)
			}
			return 84, nil
		},
		verifyNoLocks: func(_ context.Context, sp uint64) error {
			order = append(order, "verify")
			if sp != expectedSafePoint {
				t.Fatalf("verify sp=%d want=%d", sp, expectedSafePoint)
			}
			return nil
		},
		updateGCSafePoint: func(_ context.Context, sp uint64) (uint64, error) {
			order = append(order, "pd-gc")
			return sp, nil
		},
	}

	res, err := advanceGCSafePoint(t.Context(), ops, TiKVGCOptions{Owner: "node-a"})
	if err != nil {
		t.Fatal(err)
	}
	if res.SkippedLease || res.SafePoint != expectedSafePoint || res.PreviousSaved != 123 || res.ResolvedRegions != 84 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if released {
		t.Fatal("successful pass released its lease early")
	}
	if got := strings.Join(order, ","); got != "ts,lease,txn-sp,wait,resolve,verify,pd-gc" {
		t.Fatalf("step order = %s", got)
	}
}

func TestAdvanceGCSafePointSkipsWhenLeaseHeld(t *testing.T) {
	nowMillis := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).UnixMilli()
	ops := tiKVGCOps{
		getPhysicalMillis: func(context.Context) (int64, error) { return nowMillis, nil },
		acquireLease:      func(context.Context, int64, time.Duration, string) (bool, error) { return false, nil },
		releaseLease:      func(context.Context, string) { t.Fatal("must not release unacquired lease") },
		advanceTxnSafePoint: func(context.Context, uint64) (txnSafePointResult, error) {
			t.Fatal("must not advance txn safe point without lease")
			return txnSafePointResult{}, nil
		},
		resolveLocks: func(context.Context, uint64) (int, error) {
			t.Fatal("must not resolve locks without lease")
			return 0, nil
		},
		verifyNoLocks: func(context.Context, uint64) error {
			t.Fatal("must not verify locks without lease")
			return nil
		},
		updateGCSafePoint: func(context.Context, uint64) (uint64, error) {
			t.Fatal("must not update PD safe point without lease")
			return 0, nil
		},
	}

	res, err := advanceGCSafePoint(t.Context(), ops, TiKVGCOptions{})
	if err != nil || !res.SkippedLease {
		t.Fatalf("result=%+v err=%v", res, err)
	}
}

func TestAdvanceGCSafePointRefusesPDAdvanceWhenLocksRemainAndReleasesLease(t *testing.T) {
	nowMillis := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).UnixMilli()
	var releasedOwner string
	pdCalled := false
	ops := tiKVGCOps{
		getPhysicalMillis: func(context.Context) (int64, error) { return nowMillis, nil },
		acquireLease:      func(context.Context, int64, time.Duration, string) (bool, error) { return true, nil },
		releaseLease:      func(_ context.Context, owner string) { releasedOwner = owner },
		advanceTxnSafePoint: func(_ context.Context, target uint64) (txnSafePointResult, error) {
			return txnSafePointResult{safePoint: target}, nil
		},
		waitPropagation: func(context.Context, time.Duration) error { return nil },
		resolveLocks:    func(context.Context, uint64) (int, error) { return 10, nil },
		verifyNoLocks:   func(context.Context, uint64) error { return errors.New("lock still present") },
		updateGCSafePoint: func(_ context.Context, sp uint64) (uint64, error) {
			pdCalled = true
			return sp, nil
		},
	}

	_, err := advanceGCSafePoint(t.Context(), ops, TiKVGCOptions{Owner: "node-b"})
	if err == nil {
		t.Fatal("expected verify error")
	}
	if pdCalled {
		t.Fatal("PD GC safe point updated despite remaining locks")
	}
	if releasedOwner != "node-b" {
		t.Fatalf("releasedOwner=%q want node-b", releasedOwner)
	}
}

func TestAdvanceGCSafePointClampsToBlockedTxnSafePoint(t *testing.T) {
	nowMillis := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).UnixMilli()
	blocked := oracle.ComposeTS(nowMillis-(30*time.Minute).Milliseconds(), 0)
	var pdGot uint64
	ops := tiKVGCOps{
		getPhysicalMillis: func(context.Context) (int64, error) { return nowMillis, nil },
		acquireLease:      func(context.Context, int64, time.Duration, string) (bool, error) { return true, nil },
		advanceTxnSafePoint: func(context.Context, uint64) (txnSafePointResult, error) {
			return txnSafePointResult{safePoint: blocked}, nil
		},
		waitPropagation: func(context.Context, time.Duration) error { return nil },
		resolveLocks:    func(_ context.Context, sp uint64) (int, error) { return 1, nil },
		verifyNoLocks:   func(_ context.Context, sp uint64) error { return nil },
		updateGCSafePoint: func(_ context.Context, sp uint64) (uint64, error) {
			pdGot = sp
			return sp, nil
		},
	}

	res, err := advanceGCSafePoint(t.Context(), ops, TiKVGCOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if pdGot != blocked || res.SafePoint != blocked {
		t.Fatalf("got=%d res=%+v want=%d", pdGot, res, blocked)
	}
}

func TestAdvanceGCSafePointValidatesOptions(t *testing.T) {
	ops := tiKVGCOps{
		getPhysicalMillis: func(context.Context) (int64, error) { return 1000, nil },
	}
	if _, err := advanceGCSafePoint(t.Context(), ops, TiKVGCOptions{Lifetime: time.Minute}); err == nil {
		t.Fatal("accepted too-short lifetime")
	}
	for _, badLease := range []time.Duration{-time.Second, time.Minute, MinTiKVGCPropagationWait} {
		if _, err := advanceGCSafePoint(t.Context(), ops, TiKVGCOptions{LeaseDuration: badLease}); err == nil {
			t.Fatalf("accepted lease duration %s not exceeding propagation wait %s", badLease, MinTiKVGCPropagationWait)
		}
	}
	for _, badWait := range []time.Duration{-time.Second, time.Nanosecond, MinTiKVGCPropagationWait - time.Millisecond} {
		if _, err := advanceGCSafePoint(t.Context(), ops, TiKVGCOptions{PropagationWait: badWait}); err == nil {
			t.Fatalf("accepted propagation wait %s below minimum %s", badWait, MinTiKVGCPropagationWait)
		}
	}
	if _, err := advanceGCSafePoint(t.Context(), ops, TiKVGCOptions{}); err == nil {
		t.Fatal("accepted physical timestamp behind lifetime")
	}

	nowMillis := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).UnixMilli()
	var gotWait time.Duration
	boundaryOps := tiKVGCOps{
		getPhysicalMillis: func(context.Context) (int64, error) { return nowMillis, nil },
		acquireLease:      func(context.Context, int64, time.Duration, string) (bool, error) { return true, nil },
		advanceTxnSafePoint: func(_ context.Context, target uint64) (txnSafePointResult, error) {
			return txnSafePointResult{safePoint: target}, nil
		},
		waitPropagation: func(_ context.Context, d time.Duration) error {
			gotWait = d
			return nil
		},
		resolveLocks:      func(context.Context, uint64) (int, error) { return 0, nil },
		verifyNoLocks:     func(context.Context, uint64) error { return nil },
		updateGCSafePoint: func(_ context.Context, sp uint64) (uint64, error) { return sp, nil },
	}
	if _, err := advanceGCSafePoint(t.Context(), boundaryOps, TiKVGCOptions{PropagationWait: MinTiKVGCPropagationWait}); err != nil {
		t.Fatalf("rejected exact minimum propagation wait %s: %v", MinTiKVGCPropagationWait, err)
	}
	if gotWait != MinTiKVGCPropagationWait {
		t.Fatalf("gotWait=%s want=%s", gotWait, MinTiKVGCPropagationWait)
	}
}

func TestAdvanceLegacyTxnSafePointHonorsServiceSafePointAndWaits(t *testing.T) {
	nowMillis := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).UnixMilli()
	target := oracle.ComposeTS(nowMillis-DefaultTiKVGCLifetime.Milliseconds(), 0)
	prevSaved := oracle.ComposeTS(nowMillis-(2*time.Hour).Milliseconds(), 0)
	serviceBarrier := oracle.ComposeTS(nowMillis-(45*time.Minute).Milliseconds(), 0)

	var v2Unavailable atomic.Bool
	var order []string
	var savedValue string
	var gotWait time.Duration
	var resolveSP, verifySP, pdSP uint64

	ops := tiKVGCOps{
		getPhysicalMillis: func(context.Context) (int64, error) {
			order = append(order, "ts")
			return nowMillis, nil
		},
		acquireLease: func(context.Context, int64, time.Duration, string) (bool, error) {
			order = append(order, "lease")
			return true, nil
		},
		advanceTxnSafePoint: func(ctx context.Context, gotTarget uint64) (txnSafePointResult, error) {
			return advanceTxnSafePointWith(ctx, txnSafePointOps{
				gcV2Unavailable: &v2Unavailable,
				advanceV2: func(context.Context, uint64) (uint64, uint64, error) {
					order = append(order, "v2")
					return 0, 0, errors.New("rpc error: code = Unimplemented desc = unknown method AdvanceTxnSafePoint")
				},
				updateServiceGCSafePoint: func(_ context.Context, serviceID string, ttl int64, sp uint64) (uint64, error) {
					order = append(order, "service-sp")
					if serviceID != tiKVGCWorkerServiceID || ttl != math.MaxInt64 || sp != target {
						t.Fatalf("service sp args = id:%q ttl:%d sp:%d want target:%d", serviceID, ttl, sp, target)
					}
					return serviceBarrier, nil
				},
				getSavedSafePoint: func(key string) (string, error) {
					if key != tikv.GcSavedSafePoint {
						t.Fatalf("unexpected key %q", key)
					}
					return strconv.FormatUint(prevSaved, 10), nil
				},
				putSavedSafePoint: func(key, value string) error {
					order = append(order, "etcd-put")
					if key != tikv.GcSavedSafePoint {
						t.Fatalf("unexpected key %q", key)
					}
					savedValue = value
					return nil
				},
			}, gotTarget)
		},
		waitPropagation: func(_ context.Context, d time.Duration) error {
			order = append(order, "wait")
			gotWait = d
			return nil
		},
		resolveLocks: func(_ context.Context, sp uint64) (int, error) {
			order = append(order, "resolve")
			resolveSP = sp
			return 12, nil
		},
		verifyNoLocks: func(_ context.Context, sp uint64) error {
			order = append(order, "verify")
			verifySP = sp
			return nil
		},
		updateGCSafePoint: func(_ context.Context, sp uint64) (uint64, error) {
			order = append(order, "pd-gc")
			pdSP = sp
			return sp, nil
		},
	}

	res, err := advanceGCSafePoint(t.Context(), ops, TiKVGCOptions{Owner: "node-legacy"})
	if err != nil {
		t.Fatal(err)
	}
	if !v2Unavailable.Load() {
		t.Fatal("expected gcV2Unavailable to be cached after Unimplemented")
	}
	if savedValue != strconv.FormatUint(serviceBarrier, 10) {
		t.Fatalf("savedValue=%q want=%d", savedValue, serviceBarrier)
	}
	if gotWait != DefaultTiKVGCPropagationWait || DefaultTiKVGCPropagationWait != tikv.GcStateCacheInterval {
		t.Fatalf("wait=%s default=%s cache=%s", gotWait, DefaultTiKVGCPropagationWait, tikv.GcStateCacheInterval)
	}
	if resolveSP != serviceBarrier || verifySP != serviceBarrier || pdSP != serviceBarrier || res.SafePoint != serviceBarrier {
		t.Fatalf("clamped safe point mismatch: resolve=%d verify=%d pd=%d res=%+v want=%d",
			resolveSP, verifySP, pdSP, res, serviceBarrier)
	}
	if res.PreviousSaved != prevSaved {
		t.Fatalf("previous=%d want=%d", res.PreviousSaved, prevSaved)
	}
	if got := strings.Join(order, ","); got != "ts,lease,v2,service-sp,etcd-put,wait,resolve,verify,pd-gc" {
		t.Fatalf("step order = %s", got)
	}
}

func TestAdvanceLegacyTxnSafePointServiceErrorsAndMonotonicSaved(t *testing.T) {
	t.Run("service update failure aborts before etcd write", func(t *testing.T) {
		putCalled := false
		_, err := advanceTxnSafePointWith(t.Context(), txnSafePointOps{
			updateServiceGCSafePoint: func(context.Context, string, int64, uint64) (uint64, error) {
				return 0, errors.New("pd unavailable")
			},
			getSavedSafePoint: func(string) (string, error) {
				t.Fatal("must not read etcd after service safe point failure")
				return "", nil
			},
			putSavedSafePoint: func(string, string) error {
				putCalled = true
				return nil
			},
		}, 1000)
		if err == nil || putCalled {
			t.Fatalf("err=%v putCalled=%v", err, putCalled)
		}
	})

	t.Run("zero service safe point does not write etcd or advance gc", func(t *testing.T) {
		nowMillis := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).UnixMilli()
		putCalled := false
		waitCalled := false
		resolveCalled := false
		ops := tiKVGCOps{
			getPhysicalMillis: func(context.Context) (int64, error) { return nowMillis, nil },
			acquireLease:      func(context.Context, int64, time.Duration, string) (bool, error) { return true, nil },
			advanceTxnSafePoint: func(ctx context.Context, target uint64) (txnSafePointResult, error) {
				return advanceTxnSafePointWith(ctx, txnSafePointOps{
					updateServiceGCSafePoint: func(context.Context, string, int64, uint64) (uint64, error) {
						return 0, nil
					},
					putSavedSafePoint: func(string, string) error {
						putCalled = true
						return nil
					},
				}, target)
			},
			waitPropagation: func(context.Context, time.Duration) error {
				waitCalled = true
				return nil
			},
			resolveLocks: func(context.Context, uint64) (int, error) {
				resolveCalled = true
				return 0, nil
			},
			verifyNoLocks:     func(context.Context, uint64) error { return nil },
			updateGCSafePoint: func(context.Context, uint64) (uint64, error) { return 0, nil },
		}
		if _, err := advanceGCSafePoint(t.Context(), ops, TiKVGCOptions{}); err == nil {
			t.Fatal("expected error when service safe point clamps to zero")
		}
		if putCalled || waitCalled || resolveCalled {
			t.Fatalf("put=%v wait=%v resolve=%v", putCalled, waitCalled, resolveCalled)
		}
	})

	t.Run("clamped safe point behind saved does not regress etcd", func(t *testing.T) {
		putCalled := false
		res, err := advanceTxnSafePointWith(t.Context(), txnSafePointOps{
			updateServiceGCSafePoint: func(context.Context, string, int64, uint64) (uint64, error) {
				return 500, nil
			},
			getSavedSafePoint: func(string) (string, error) { return "600", nil },
			putSavedSafePoint: func(string, string) error {
				putCalled = true
				return nil
			},
		}, 1000)
		if err != nil {
			t.Fatal(err)
		}
		if putCalled || res.safePoint != 500 || res.previous != 600 {
			t.Fatalf("putCalled=%v res=%+v", putCalled, res)
		}
	})
}

func TestAdvanceGCSafePointCancelsDuringPropagationWaitAndReleasesLease(t *testing.T) {
	nowMillis := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).UnixMilli()
	ctx, cancel := context.WithCancel(t.Context())
	var releasedOwner string
	resolveCalled := false
	pdCalled := false

	ops := tiKVGCOps{
		getPhysicalMillis: func(context.Context) (int64, error) { return nowMillis, nil },
		acquireLease:      func(context.Context, int64, time.Duration, string) (bool, error) { return true, nil },
		releaseLease:      func(_ context.Context, owner string) { releasedOwner = owner },
		advanceTxnSafePoint: func(_ context.Context, target uint64) (txnSafePointResult, error) {
			go func() {
				time.Sleep(10 * time.Millisecond)
				cancel()
			}()
			return txnSafePointResult{safePoint: target}, nil
		},
		waitPropagation: waitForContext,
		resolveLocks: func(context.Context, uint64) (int, error) {
			resolveCalled = true
			return 0, nil
		},
		verifyNoLocks: func(context.Context, uint64) error { return nil },
		updateGCSafePoint: func(context.Context, uint64) (uint64, error) {
			pdCalled = true
			return 0, nil
		},
	}

	_, err := advanceGCSafePoint(ctx, ops, TiKVGCOptions{Owner: "node-cancel", LeaseDuration: 2 * time.Hour, PropagationWait: time.Hour})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v want context.Canceled", err)
	}
	if resolveCalled || pdCalled {
		t.Fatalf("resolveCalled=%v pdCalled=%v after cancellation", resolveCalled, pdCalled)
	}
	if releasedOwner != "node-cancel" {
		t.Fatalf("releasedOwner=%q want node-cancel", releasedOwner)
	}
}
