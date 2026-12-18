package kv

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tikv/client-go/v2/oracle"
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
		advanceTxnSafePoint: func(_ context.Context, target uint64) (uint64, uint64, error) {
			order = append(order, "txn-sp")
			if target != expectedSafePoint {
				t.Fatalf("target=%d want=%d", target, expectedSafePoint)
			}
			return target, 123, nil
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
	if got := strings.Join(order, ","); got != "ts,lease,txn-sp,resolve,verify,pd-gc" {
		t.Fatalf("step order = %s", got)
	}
}

func TestAdvanceGCSafePointSkipsWhenLeaseHeld(t *testing.T) {
	nowMillis := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).UnixMilli()
	ops := tiKVGCOps{
		getPhysicalMillis: func(context.Context) (int64, error) { return nowMillis, nil },
		acquireLease:      func(context.Context, int64, time.Duration, string) (bool, error) { return false, nil },
		releaseLease:      func(context.Context, string) { t.Fatal("must not release unacquired lease") },
		advanceTxnSafePoint: func(context.Context, uint64) (uint64, uint64, error) {
			t.Fatal("must not advance txn safe point without lease")
			return 0, 0, nil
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
		getPhysicalMillis:   func(context.Context) (int64, error) { return nowMillis, nil },
		acquireLease:        func(context.Context, int64, time.Duration, string) (bool, error) { return true, nil },
		releaseLease:        func(_ context.Context, owner string) { releasedOwner = owner },
		advanceTxnSafePoint: func(_ context.Context, target uint64) (uint64, uint64, error) { return target, 0, nil },
		resolveLocks:        func(context.Context, uint64) (int, error) { return 10, nil },
		verifyNoLocks:       func(context.Context, uint64) error { return errors.New("lock still present") },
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
		getPhysicalMillis:   func(context.Context) (int64, error) { return nowMillis, nil },
		acquireLease:        func(context.Context, int64, time.Duration, string) (bool, error) { return true, nil },
		advanceTxnSafePoint: func(context.Context, uint64) (uint64, uint64, error) { return blocked, 0, nil },
		resolveLocks:        func(_ context.Context, sp uint64) (int, error) { return 1, nil },
		verifyNoLocks:       func(_ context.Context, sp uint64) error { return nil },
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
	if _, err := advanceGCSafePoint(t.Context(), ops, TiKVGCOptions{LeaseDuration: -time.Second}); err == nil {
		t.Fatal("accepted negative lease duration")
	}
	if _, err := advanceGCSafePoint(t.Context(), ops, TiKVGCOptions{}); err == nil {
		t.Fatal("accepted physical timestamp behind lifetime")
	}
}
