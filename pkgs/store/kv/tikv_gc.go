package kv

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/tikv/client-go/v2/config/retry"
	tikverr "github.com/tikv/client-go/v2/error"
	"github.com/tikv/client-go/v2/oracle"
	"github.com/tikv/client-go/v2/tikv"
	"github.com/tikv/client-go/v2/txnkv/transaction"
	"github.com/tikv/pd/client/constants"
)

const (
	// DefaultTiKVGCLifetime retains 15 minutes of MVCC history behind the
	// current PD physical timestamp before resolving locks and advancing GC.
	DefaultTiKVGCLifetime = 15 * time.Minute
	// MinTiKVGCLifetime prevents advancing GC too close to live transactions.
	MinTiKVGCLifetime = 5 * time.Minute
	// DefaultTiKVGCLeaseDuration bounds how long one cluster member retains
	// exclusive GC ownership across servers sharing a TiKV cluster.
	DefaultTiKVGCLeaseDuration = 5 * time.Minute
)

// TiKVGCOptions configures one TiKV MVCC GC safe-point pass.
type TiKVGCOptions struct {
	// Lifetime is how far behind the current PD physical timestamp the target
	// safe point is placed. Zero selects DefaultTiKVGCLifetime.
	Lifetime time.Duration
	// LeaseDuration bounds the distributed GC lease held across shared servers.
	// Zero selects DefaultTiKVGCLeaseDuration.
	LeaseDuration time.Duration
	// Owner identifies the caller claiming the GC lease. Empty generates a
	// random token.
	Owner string
}

// TiKVGCResult summarizes one TiKV MVCC GC pass.
type TiKVGCResult struct {
	SkippedLease    bool
	SafePoint       uint64
	PreviousSaved   uint64
	ResolvedRegions int
}

type tiKVGCLease struct {
	expiresAtMillis int64
	owner           string
}

func tiKVGCLeaseKey() []byte {
	return append(bytes.Clone(tiKVNamespace), 4, 'g', 'c', '-', 'l', 'e', 'a', 's', 'e')
}

func (l tiKVGCLease) encode() []byte {
	raw := make([]byte, 1+8, 1+8+len(l.owner))
	raw[0] = 1
	binary.BigEndian.PutUint64(raw[1:9], uint64(l.expiresAtMillis))
	return append(raw, l.owner...)
}

func decodeTiKVGCLease(raw []byte) (tiKVGCLease, bool) {
	if len(raw) < 9 || raw[0] != 1 {
		return tiKVGCLease{}, false
	}
	return tiKVGCLease{
		expiresAtMillis: int64(binary.BigEndian.Uint64(raw[1:9])),
		owner:           string(raw[9:]),
	}, true
}

func randomGCLeaseOwner() string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

type tiKVGCOps struct {
	getPhysicalMillis   func(context.Context) (int64, error)
	acquireLease        func(context.Context, int64, time.Duration, string) (bool, error)
	releaseLease        func(context.Context, string)
	advanceTxnSafePoint func(context.Context, uint64) (safePoint uint64, previous uint64, err error)
	resolveLocks        func(context.Context, uint64) (int, error)
	verifyNoLocks       func(context.Context, uint64) error
	updateGCSafePoint   func(context.Context, uint64) (uint64, error)
}

// AdvanceGCSafePoint coordinates one cluster-wide TiKV MVCC GC pass. It claims
// an internal lease key using PD physical time, monotonically advances the
// transaction safe point (supporting both PD 9+ GC states and PD 8.5 etcd
// saved_safe_point), resolves locks at or below the safe point, verifies zero
// matching locks remain, and advances PD's GC safe point.
func (s *TiKV) AdvanceGCSafePoint(ctx context.Context, opts TiKVGCOptions) (TiKVGCResult, error) {
	pdClient := s.client.GetPDClient()
	if pdClient == nil {
		return TiKVGCResult{}, errors.New("kv: tikv pd client is nil")
	}
	ops := tiKVGCOps{
		getPhysicalMillis: func(ctx context.Context) (int64, error) {
			physical, _, err := pdClient.GetTS(ctx)
			if err != nil {
				return 0, tiKVError("gc get ts", err)
			}
			return physical, nil
		},
		acquireLease: s.acquireGCLease,
		releaseLease: s.releaseGCLease,
		advanceTxnSafePoint: func(ctx context.Context, target uint64) (uint64, uint64, error) {
			return s.advanceTxnSafePoint(ctx, target)
		},
		resolveLocks: func(ctx context.Context, safePoint uint64) (int, error) {
			resolver := tikv.NewRegionLockResolver("gizclaw-gc", s.client)
			stat, err := tikv.ResolveLocksForRange(
				ctx,
				resolver,
				safePoint,
				[]byte(""),
				[]byte(""),
				tikv.NewGcResolveLockMaxBackoffer,
				tikv.GCScanLockLimit,
			)
			if err != nil {
				return stat.CompletedRegions, tiKVError("gc resolve locks", err)
			}
			return stat.CompletedRegions, nil
		},
		verifyNoLocks: func(ctx context.Context, safePoint uint64) error {
			return s.verifyNoLocksBefore(ctx, safePoint)
		},
		updateGCSafePoint: func(ctx context.Context, safePoint uint64) (uint64, error) {
			//nolint:staticcheck // UpdateGCSafePoint works on both PD 8.5 LTS and PD 9.x.
			updated, err := pdClient.UpdateGCSafePoint(ctx, safePoint)
			if err != nil {
				return 0, tiKVError("gc update pd safe point", err)
			}
			return updated, nil
		},
	}
	return advanceGCSafePoint(ctx, ops, opts)
}

func advanceGCSafePoint(ctx context.Context, ops tiKVGCOps, opts TiKVGCOptions) (TiKVGCResult, error) {
	if err := ctx.Err(); err != nil {
		return TiKVGCResult{}, err
	}
	lifetime := opts.Lifetime
	if lifetime == 0 {
		lifetime = DefaultTiKVGCLifetime
	}
	if lifetime < MinTiKVGCLifetime {
		return TiKVGCResult{}, fmt.Errorf("kv: tikv gc lifetime %s must be at least %s", lifetime, MinTiKVGCLifetime)
	}
	leaseDuration := opts.LeaseDuration
	if leaseDuration == 0 {
		leaseDuration = DefaultTiKVGCLeaseDuration
	}
	if leaseDuration <= 0 {
		return TiKVGCResult{}, fmt.Errorf("kv: tikv gc lease duration %s must be positive", leaseDuration)
	}
	owner := strings.TrimSpace(opts.Owner)
	if owner == "" {
		owner = randomGCLeaseOwner()
	}

	nowMillis, err := ops.getPhysicalMillis(ctx)
	if err != nil {
		return TiKVGCResult{}, err
	}
	lifetimeMillis := lifetime.Milliseconds()
	if nowMillis <= lifetimeMillis {
		return TiKVGCResult{}, fmt.Errorf("kv: tikv pd physical timestamp %d precedes gc lifetime %s", nowMillis, lifetime)
	}
	targetSafePoint := oracle.ComposeTS(nowMillis-lifetimeMillis, 0)

	acquired, err := ops.acquireLease(ctx, nowMillis, leaseDuration, owner)
	if err != nil {
		return TiKVGCResult{}, err
	}
	if !acquired {
		return TiKVGCResult{SkippedLease: true}, nil
	}

	succeeded := false
	defer func() {
		if !succeeded && ops.releaseLease != nil {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			ops.releaseLease(releaseCtx, owner)
		}
	}()

	txnSafePoint, prevSaved, err := ops.advanceTxnSafePoint(ctx, targetSafePoint)
	if err != nil {
		return TiKVGCResult{}, err
	}
	if txnSafePoint == 0 {
		return TiKVGCResult{}, errors.New("kv: tikv gc transaction safe point remained zero")
	}
	txnSafePoint = min(txnSafePoint, targetSafePoint)

	resolvedRegions, err := ops.resolveLocks(ctx, txnSafePoint)
	if err != nil {
		return TiKVGCResult{}, err
	}
	if err := ops.verifyNoLocks(ctx, txnSafePoint); err != nil {
		return TiKVGCResult{}, err
	}

	gcSafePoint, err := ops.updateGCSafePoint(ctx, txnSafePoint)
	if err != nil {
		return TiKVGCResult{}, err
	}
	succeeded = true
	return TiKVGCResult{
		SafePoint:       gcSafePoint,
		PreviousSaved:   prevSaved,
		ResolvedRegions: resolvedRegions,
	}, nil
}

func (s *TiKV) acquireGCLease(ctx context.Context, nowMillis int64, leaseDuration time.Duration, owner string) (bool, error) {
	key := tiKVGCLeaseKey()
	next := tiKVGCLease{expiresAtMillis: nowMillis + leaseDuration.Milliseconds(), owner: owner}.encode()
	return s.update(ctx, func(tx *transaction.KVTxn) (bool, error) {
		raw, err := tx.Get(ctx, key)
		if err != nil && !tikverr.IsErrNotFound(err) {
			return false, err
		}
		if err == nil {
			if existing, ok := decodeTiKVGCLease(raw.Value); ok && existing.expiresAtMillis > nowMillis && existing.owner != owner {
				return false, nil
			}
		}
		if err := tx.Set(key, next); err != nil {
			return false, err
		}
		return true, ctx.Err()
	})
}

func (s *TiKV) releaseGCLease(ctx context.Context, owner string) {
	key := tiKVGCLeaseKey()
	_, _ = s.update(ctx, func(tx *transaction.KVTxn) (bool, error) {
		raw, err := tx.Get(ctx, key)
		if err != nil {
			if tikverr.IsErrNotFound(err) {
				return false, nil
			}
			return false, err
		}
		existing, ok := decodeTiKVGCLease(raw.Value)
		if !ok || existing.owner != owner {
			return false, nil
		}
		if err := tx.Delete(key); err != nil {
			return false, err
		}
		return true, ctx.Err()
	})
}

func (s *TiKV) advanceTxnSafePoint(ctx context.Context, target uint64) (uint64, uint64, error) {
	pdClient := s.client.GetPDClient()
	if !s.gcV2Unavailable.Load() {
		res, err := pdClient.GetGCInternalController(constants.NullKeyspaceID).AdvanceTxnSafePoint(ctx, target)
		if err == nil {
			effective := min(target, res.NewTxnSafePoint)
			return effective, res.OldTxnSafePoint, nil
		}
		if !isUnimplementedRPCError(err) {
			return 0, 0, tiKVError("gc advance txn safe point", err)
		}
		s.gcV2Unavailable.Store(true)
	}

	spkv := s.client.GetSafePointKV()
	if spkv == nil {
		return target, 0, nil
	}
	savedStr, err := spkv.Get(tikv.GcSavedSafePoint)
	if err != nil {
		return 0, 0, tiKVError("gc read saved safe point", err)
	}
	var prevSaved uint64
	if savedStr != "" {
		prevSaved, err = strconv.ParseUint(savedStr, 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("kv: parse tikv saved safe point %q: %w", savedStr, err)
		}
	}
	if target > prevSaved {
		if err := spkv.Put(tikv.GcSavedSafePoint, strconv.FormatUint(target, 10)); err != nil {
			return 0, prevSaved, tiKVError("gc write saved safe point", err)
		}
	}
	return target, prevSaved, nil
}

func (s *TiKV) verifyNoLocksBefore(ctx context.Context, safePoint uint64) error {
	resolver := tikv.NewRegionLockResolver("gizclaw-gc-verify", s.client)
	var key []byte
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		bo := retry.NewBackofferWithVars(ctx, 20000, nil)
		locks, loc, err := resolver.ScanLocksInOneRegion(bo, key, nil, safePoint, tikv.GCScanLockLimit)
		if err != nil {
			return tiKVError("gc verify locks", err)
		}
		if len(locks) > 0 {
			return fmt.Errorf("kv: tikv gc found %d unresolved locks at or below safe point %d in region %d",
				len(locks), safePoint, loc.Region.GetID())
		}
		key = loc.EndKey
		if len(key) == 0 {
			return nil
		}
	}
}

func isUnimplementedRPCError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "code = Unimplemented") || strings.Contains(msg, "unknown method AdvanceTxnSafePoint")
}
