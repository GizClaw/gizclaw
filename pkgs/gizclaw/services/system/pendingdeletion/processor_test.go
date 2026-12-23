package pendingdeletion

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/store/kv"
	storemetrics "github.com/GizClaw/gizclaw-go/pkgs/store/metrics"
)

type scanTestSource struct {
	Source
	name    string
	pages   [][]Reference
	nexts   []string
	mu      sync.Mutex
	calls   int
	cursors []string
}

func (s *scanTestSource) Name() string  { return s.name }
func (s *scanTestSource) Kinds() []Kind { return []Kind{KindPeer} }
func (s *scanTestSource) ScanDue(_ context.Context, _ time.Time, _ int, cursor string) ([]Reference, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cursors = append(s.cursors, cursor)
	page := s.calls
	s.calls++
	if page >= len(s.pages) {
		return nil, "", nil
	}
	next := ""
	if page < len(s.nexts) {
		next = s.nexts[page]
	} else if page+1 < len(s.pages) && len(s.pages[page]) > 0 {
		next = s.pages[page][len(s.pages[page])-1].DeletionID
	}
	return s.pages[page], next, nil
}

func TestProcessorScanAdvancesBoundedSourceCursorsAndRotatesSources(t *testing.T) {
	first := &scanTestSource{name: "first", pages: [][]Reference{
		{{Source: "first", DeletionID: "first-9"}},
		{{Source: "first", DeletionID: "first-0"}},
	}}
	second := &scanTestSource{name: "second", pages: [][]Reference{
		{{Source: "second", DeletionID: "second-1"}},
	}}
	registry := NewRegistry()
	for _, source := range []*scanTestSource{first, second} {
		if err := registry.Register(source, &registryTestHandler{kind: KindPeer}); err != nil {
			t.Fatal(err)
		}
	}
	processor := &Processor{registry: registry, config: Config{PageSize: 1}, now: time.Now}
	dispatch := make(chan dispatchItem, 3)
	processor.scan(context.Background(), dispatch)
	if got := len(dispatch); got != 2 {
		t.Fatalf("first scan dispatch count = %d, want 2", got)
	}
	processor.scan(context.Background(), dispatch)
	got := []string{(<-dispatch).ref.DeletionID, (<-dispatch).ref.DeletionID, (<-dispatch).ref.DeletionID}
	want := []string{"first-9", "second-1", "first-0"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("dispatch order = %v, want %v", got, want)
		}
	}
	if len(first.cursors) != 2 || first.cursors[0] != "" || first.cursors[1] != "first-9" {
		t.Fatalf("first source cursors = %v, want initial and advanced cursors", first.cursors)
	}
	processor.scan(t.Context(), dispatch)
	if len(dispatch) != 0 {
		t.Fatal("tail reset unexpectedly redispatched exhausted pages")
	}
	if len(first.cursors) != 3 || first.cursors[2] != "" {
		t.Fatalf("first source cursors = %v, want reset after reaching tail", first.cursors)
	}
}

func TestProcessorScanPassesSparsePageBeforeLaterDueWork(t *testing.T) {
	source := &scanTestSource{
		name:  "peer",
		pages: [][]Reference{nil, {{Source: "peer", DeletionID: "due-later"}}},
		nexts: []string{"future-first", ""},
	}
	registry := NewRegistry()
	if err := registry.Register(source, &registryTestHandler{kind: KindPeer}); err != nil {
		t.Fatal(err)
	}
	processor := &Processor{registry: registry, config: Config{PageSize: 1}, now: time.Now}
	dispatch := make(chan dispatchItem, 1)
	processor.scan(t.Context(), dispatch)
	if len(dispatch) != 0 {
		t.Fatal("sparse first page unexpectedly dispatched work")
	}
	processor.scan(t.Context(), dispatch)
	if len(dispatch) != 1 || (<-dispatch).ref.DeletionID != "due-later" {
		t.Fatal("later due work was not reached after advancing the source cursor")
	}
	if got := source.cursors; len(got) != 2 || got[0] != "" || got[1] != "future-first" {
		t.Fatalf("source cursors = %v, want bounded forward progress", got)
	}
}

type finalizingKVHandler struct {
	kind   Kind
	source KVSource
	calls  atomic.Int64
}

type notifyingKVSource struct {
	KVSource
	once    sync.Once
	scanned chan struct{}
}

func (s *notifyingKVSource) ScanDue(ctx context.Context, now time.Time, limit int, cursor string) ([]Reference, string, error) {
	refs, next, err := s.KVSource.ScanDue(ctx, now, limit, cursor)
	s.once.Do(func() { close(s.scanned) })
	return refs, next, err
}

func (*notifyingKVSource) ActiveStats(context.Context, time.Time) (int64, time.Time, error) {
	return 2, time.Now().Add(-time.Minute), nil
}

func (h *finalizingKVHandler) Kind() Kind { return h.kind }
func (h *finalizingKVHandler) Handle(ctx context.Context, claim Claim) error {
	if err := h.source.Finalize(ctx, claim, time.Now().UTC(), nil); err != nil {
		return err
	}

	h.calls.Add(1)
	return nil
}

func TestTwoProcessorsCannotFinalizeOneKVTaskTwice(t *testing.T) {
	ctx := context.Background()
	store := kv.NewMemory(nil)
	record, err := New(KindPeer, "peer-one", nil, ReasonPeerDelete, struct{}{}, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := CreateOrGet(ctx, store, record); err != nil {
		t.Fatal(err)
	}
	source := KVSource{Store: store, SourceName: "peer", OwnedKinds: []Kind{KindPeer}}
	handler := &finalizingKVHandler{kind: KindPeer, source: source}
	registry := NewRegistry()
	if err := registry.Register(source, handler); err != nil {
		t.Fatal(err)
	}
	config := Config{
		ScanInterval: 5 * time.Millisecond, PageSize: 1, DispatchCapacity: 2, Workers: 1,
		LeaseDuration: time.Second, AttemptTimeout: 500 * time.Millisecond,
		RetryInitial: time.Millisecond, RetryMax: time.Second, MaxAttempts: 3,
	}
	first, err := NewProcessor(registry, config, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewProcessor(registry, config, nil)
	if err != nil {
		t.Fatal(err)
	}
	first.Start(ctx)
	second.Start(ctx)
	t.Cleanup(first.Close)
	t.Cleanup(second.Close)

	deadline := time.Now().Add(3 * time.Second)
	for {
		_, err := source.GetTask(ctx, record.DeletionID)
		if errors.Is(err, ErrNotFound) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("task was not finalized")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := handler.calls.Load(); got != 1 {
		t.Fatalf("handler finalizations = %d, want 1", got)
	}
}

func TestProcessorWakeRunsCommittedTaskAndEmitsBoundedMetrics(t *testing.T) {
	ctx := context.Background()
	store := kv.NewMemory(nil)
	baseSource := KVSource{Store: store, SourceName: "peer", OwnedKinds: []Kind{KindPeer}}
	source := &notifyingKVSource{KVSource: baseSource, scanned: make(chan struct{})}
	handler := &finalizingKVHandler{kind: KindPeer, source: baseSource}
	registry := NewRegistry()
	if err := registry.Register(source, handler); err != nil {
		t.Fatal(err)
	}
	metricStore := storemetrics.NewMemoryStore()
	processor, err := NewProcessor(registry, Config{
		ScanInterval: time.Hour, PageSize: 1, DispatchCapacity: 1, Workers: 1,
		LeaseDuration: time.Second, AttemptTimeout: 500 * time.Millisecond,
		RetryInitial: time.Millisecond, RetryMax: time.Second, MaxAttempts: 3,
	}, metricStore)
	if err != nil {
		t.Fatal(err)
	}
	processor.Start(ctx)
	t.Cleanup(processor.Close)
	select {
	case <-source.scanned:
	case <-time.After(time.Second):
		t.Fatal("initial scan did not run")
	}
	record, err := New(KindPeer, "peer-wake", nil, ReasonPeerDelete, struct{}{}, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := CreateOrGet(ctx, store, record); err != nil {
		t.Fatal(err)
	}
	processor.Wake()
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, err := baseSource.GetTask(ctx, record.DeletionID)
		if errors.Is(err, ErrNotFound) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("woken task was not finalized")
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, name := range []string{
		"gizclaw_pending_deletion_active_depth",
		"gizclaw_pending_deletion_oldest_age_seconds",
		"gizclaw_pending_deletion_events_total",
		"gizclaw_pending_deletion_active_workers",
		"gizclaw_pending_deletion_phase_latency_seconds",
	} {
		for {
			series, err := metricStore.Latest(ctx, storemetrics.LatestQuery{
				Selector: storemetrics.Selector{Name: name}, At: time.Now().Add(time.Second), Lookback: time.Minute,
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(series) > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("metric %q was not emitted", name)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

type outcomeTestHandler struct {
	handle func(context.Context, Claim) error
}

func (*outcomeTestHandler) Kind() Kind { return KindPeer }
func (h *outcomeTestHandler) Handle(ctx context.Context, claim Claim) error {
	return h.handle(ctx, claim)
}

type retryPolicyTestHandler struct {
	outcomeTestHandler
	interval time.Duration
	minimum  int
}

func (h *retryPolicyTestHandler) RetryPolicy() (time.Duration, int) {
	return h.interval, h.minimum
}

func TestProcessorRetryPolicyScheduling(t *testing.T) {
	for _, test := range []struct {
		name       string
		policy     bool
		outcome    error
		delay      time.Duration
		wantStatus Status
		wantCode   string
	}{
		{name: "retryable", policy: true, outcome: Retryable("transient", "transient", nil), delay: time.Hour, wantStatus: StatusRetryWait, wantCode: "transient"},
		{name: "unclassified", policy: true, outcome: errors.New("unexpected failure"), delay: time.Hour, wantStatus: StatusRetryWait, wantCode: "handler_error"},
		{name: "timeout", policy: true, delay: time.Hour, wantStatus: StatusRetryWait, wantCode: "attempt_timeout"},
		{name: "deferred", policy: true, outcome: Deferred("wait", "wait", 17*time.Minute), delay: 17 * time.Minute, wantStatus: StatusRetryWait, wantCode: "wait"},
		{name: "terminal", policy: true, outcome: Terminal("unsafe", "unsafe", nil), wantStatus: StatusFailed, wantCode: "unsafe"},
		{name: "ordinary retry budget", outcome: Retryable("ordinary", "ordinary", nil), wantStatus: StatusFailed, wantCode: "ordinary"},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			finished := now.Add(20 * time.Second)
			store := kv.NewMemory(nil)
			source := KVSource{Store: store, SourceName: "peer", OwnedKinds: []Kind{KindPeer}}
			record, err := New(KindPeer, "policy-scheduling", nil, ReasonPeerDelete, struct{}{}, now)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := CreateOrGet(t.Context(), store, record); err != nil {
				t.Fatal(err)
			}
			task, raw, err := source.loadTask(t.Context(), record.DeletionID)
			if err != nil {
				t.Fatal(err)
			}
			task.FailureCount, task.ExecutionCount = 9, 9
			if matched, err := source.writeTask(t.Context(), task, raw); err != nil || !matched {
				t.Fatalf("seed failures = %v, %v", matched, err)
			}
			baseHandler := outcomeTestHandler{handle: func(ctx context.Context, _ Claim) error {
				if test.name == "timeout" {
					<-ctx.Done()
				}
				now = finished
				return test.outcome
			}}
			var handler Handler = &baseHandler
			if test.policy {
				handler = &retryPolicyTestHandler{outcomeTestHandler: baseHandler, interval: time.Hour, minimum: 32}
			}
			registry := NewRegistry()
			if err := registry.Register(source, handler); err != nil {
				t.Fatal(err)
			}
			config := DefaultConfig()
			config.AttemptTimeout = 10 * time.Millisecond
			processor, err := NewProcessor(registry, config, nil)
			if err != nil {
				t.Fatal(err)
			}
			processor.now = func() time.Time { return now }
			processor.process(t.Context(), dispatchItem{source: source, ref: Reference{Source: source.Name(), DeletionID: record.DeletionID, MarkerFingerprint: task.MarkerFingerprint}})
			current, err := source.GetTask(t.Context(), record.DeletionID)
			if err != nil || current.Status != test.wantStatus || current.LastErrorCode != test.wantCode || current.ExecutionCount != 10 {
				t.Fatalf("processed task = %#v, %v", current, err)
			}
			if test.name == "deferred" {
				if current.FailureCount != 9 {
					t.Fatalf("deferral consumed failure budget: %d", current.FailureCount)
				}
			} else if current.FailureCount != 10 {
				t.Fatalf("failure count = %d, want 10", current.FailureCount)
			}
			if test.policy && !current.NextAttemptAt.Equal(finished.Add(test.delay)) {
				t.Fatalf("next attempt = %v, want completion + %v", current.NextAttemptAt, test.delay)
			}
		})
	}
}

func TestProcessorRetryPolicyFailureLimit(t *testing.T) {
	for _, configuredLimit := range []int{10, 40} {
		t.Run(map[int]string{10: "policy minimum", 40: "larger configured limit"}[configuredLimit], func(t *testing.T) {
			now := time.Unix(1000, 0)
			store := kv.NewMemory(nil)
			source := KVSource{Store: store, SourceName: "peer", OwnedKinds: []Kind{KindPeer}}
			record, err := New(KindPeer, "policy-limit", nil, ReasonPeerDelete, struct{}{}, now)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := CreateOrGet(t.Context(), store, record); err != nil {
				t.Fatal(err)
			}
			calls := 0
			handler := &retryPolicyTestHandler{
				outcomeTestHandler: outcomeTestHandler{handle: func(context.Context, Claim) error {
					calls++
					now = now.Add(20 * time.Second)
					return Retryable("temporary", "temporary", nil)
				}}, interval: time.Hour, minimum: 32,
			}
			registry := NewRegistry()
			if err := registry.Register(source, handler); err != nil {
				t.Fatal(err)
			}
			config := DefaultConfig()
			config.MaxAttempts = configuredLimit
			processor, err := NewProcessor(registry, config, nil)
			if err != nil {
				t.Fatal(err)
			}
			processor.now = func() time.Time { return now }
			limit := max(configuredLimit, 32)
			for attempt := 1; attempt <= limit; attempt++ {
				refs, _, err := source.ScanDue(t.Context(), now, 1, "")
				if err != nil || len(refs) != 1 {
					t.Fatalf("due at attempt %d = %v, %v", attempt, refs, err)
				}
				processor.process(t.Context(), dispatchItem{source: source, ref: refs[0]})
				task, err := source.GetTask(t.Context(), record.DeletionID)
				wantStatus := StatusRetryWait
				if attempt == limit {
					wantStatus = StatusFailed
				}
				if err != nil || task.Status != wantStatus || task.FailureCount != attempt || task.ExecutionCount != attempt || !task.NextAttemptAt.Equal(now.Add(time.Hour)) {
					t.Fatalf("attempt %d task = %#v, %v", attempt, task, err)
				}
				now = task.NextAttemptAt
			}
			refs, _, err := source.ScanDue(t.Context(), now.Add(time.Hour), 1, "")
			if err != nil || len(refs) != 0 || calls != limit {
				t.Fatalf("failed task rediscovered: refs=%v, calls=%d, error=%v", refs, calls, err)
			}
		})
	}
}

type panicHandler struct{}

func (*panicHandler) Kind() Kind { return KindPeer }
func (*panicHandler) Handle(context.Context, Claim) error {
	panic("sensitive panic payload")
}

type timeoutHandler struct{}

func (*timeoutHandler) Kind() Kind { return KindPeer }
func (*timeoutHandler) Handle(ctx context.Context, _ Claim) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestProcessorPersistsAttemptTimeoutAsRetryableFailure(t *testing.T) {
	ctx := context.Background()
	store := kv.NewMemory(nil)
	record, err := New(KindPeer, "peer-timeout", nil, ReasonPeerDelete, struct{}{}, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := CreateOrGet(ctx, store, record); err != nil {
		t.Fatal(err)
	}
	source := KVSource{Store: store, SourceName: "peer", OwnedKinds: []Kind{KindPeer}}
	registry := NewRegistry()
	if err := registry.Register(source, &timeoutHandler{}); err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(registry, Config{
		ScanInterval: time.Second, PageSize: 1, DispatchCapacity: 1, Workers: 1,
		LeaseDuration: 200 * time.Millisecond, AttemptTimeout: 20 * time.Millisecond,
		RetryInitial: time.Second, RetryMax: time.Second, MaxAttempts: 3,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	processor.Start(ctx)
	t.Cleanup(processor.Close)
	deadline := time.Now().Add(time.Second)
	for {
		task, err := source.GetTask(ctx, record.DeletionID)
		if err != nil {
			t.Fatal(err)
		}
		if task.Status == StatusRetryWait {
			if task.FailureCount != 1 || task.LastErrorCode != "attempt_timeout" {
				t.Fatalf("timeout task = %#v", task)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout task remained in status %q", task.Status)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestProcessorContainsHandlerPanicAsSafeTerminalFailure(t *testing.T) {
	ctx := context.Background()
	store := kv.NewMemory(nil)
	record, err := New(KindPeer, "peer-panic", nil, ReasonPeerDelete, struct{}{}, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := CreateOrGet(ctx, store, record); err != nil {
		t.Fatal(err)
	}
	source := KVSource{Store: store, SourceName: "peer", OwnedKinds: []Kind{KindPeer}}
	registry := NewRegistry()
	if err := registry.Register(source, &panicHandler{}); err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(registry, Config{
		ScanInterval: 5 * time.Millisecond, PageSize: 1, DispatchCapacity: 1, Workers: 1,
		LeaseDuration: time.Second, AttemptTimeout: 500 * time.Millisecond,
		RetryInitial: time.Millisecond, RetryMax: time.Second, MaxAttempts: 3,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	processor.Start(ctx)
	t.Cleanup(processor.Close)
	deadline := time.Now().Add(3 * time.Second)
	for {
		task, err := source.GetTask(ctx, record.DeletionID)
		if err != nil {
			t.Fatal(err)
		}
		if task.Status == StatusFailed {
			if task.LastErrorCode != "handler_panic" || task.LastErrorMessage != "cleanup handler panicked" {
				t.Fatalf("safe failure = %q, %q", task.LastErrorCode, task.LastErrorMessage)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("panic task did not fail")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// scanErrorRecordingSource reports the error of every failed scan so a test can
// assert what a racing store close answers.
type scanErrorRecordingSource struct {
	KVSource
	errs chan error
}

func (s *scanErrorRecordingSource) ScanDue(
	ctx context.Context, now time.Time, limit int, cursor string,
) ([]Reference, string, error) {
	refs, next, err := s.KVSource.ScanDue(ctx, now, limit, cursor)
	if err != nil {
		select {
		case s.errs <- err:
		default:
		}
	}
	return refs, next, err
}

type syncBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func TestProcessorScanRacingStoreCloseLogsErrorAndExitsCleanly(t *testing.T) {
	ctx := context.Background()
	store, err := kv.NewBadgerInMemory(nil)
	if err != nil {
		t.Fatalf("NewBadgerInMemory: %v", err)
	}
	record, err := New(KindPeer, "peer-close-race", nil, ReasonPeerDelete, struct{}{}, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := CreateOrGet(ctx, store, record); err != nil {
		t.Fatal(err)
	}
	source := &scanErrorRecordingSource{
		KVSource: KVSource{Store: store, SourceName: "peer", OwnedKinds: []Kind{KindPeer}},
		errs:     make(chan error, 1),
	}
	registry := NewRegistry()
	if err := registry.Register(source, &noopHandler{}); err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(registry, Config{
		ScanInterval: time.Millisecond, PageSize: 1, DispatchCapacity: 1, Workers: 1,
		LeaseDuration: time.Second, AttemptTimeout: 500 * time.Millisecond,
		RetryInitial: time.Millisecond, RetryMax: time.Second, MaxAttempts: 3,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	var logs syncBuffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	processor.Start(ctx)
	// The store closes under a running scanner: without the closed-store guard
	// BadgerDB panics here and takes the whole test binary down.
	if err := store.Close(); err != nil {
		t.Fatalf("store Close: %v", err)
	}

	select {
	case scanErr := <-source.errs:
		if !errors.Is(scanErr, kv.ErrStoreClosed) {
			t.Fatalf("ScanDue after store Close error = %v, want %v", scanErr, kv.ErrStoreClosed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("scan did not report the closed store")
	}

	closed := make(chan struct{})
	go func() {
		processor.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("processor did not stop after the store closed")
	}

	if !strings.Contains(logs.String(), "pending deletion: source scan failed") || !strings.Contains(logs.String(), "source_name=peer") || !strings.Contains(logs.String(), "kv: store closed") {
		t.Fatalf("scan error was not logged, log = %q", logs.String())
	}
}

type noopHandler struct{}

func (*noopHandler) Kind() Kind                          { return KindPeer }
func (*noopHandler) Handle(context.Context, Claim) error { return nil }

type admissionKVHandler struct {
	finalizingKVHandler
	admission error
}

func (h *admissionKVHandler) CheckTask(context.Context, Task) error { return h.admission }

func TestProcessorDoesNotClaimForeignHomeTask(t *testing.T) {
	ctx := t.Context()
	source := KVSource{Store: kv.NewMemory(nil), SourceName: "peer", OwnedKinds: []Kind{KindPeer}}
	record, err := New(KindPeer, "foreign", nil, ReasonPeerDelete, map[string]string{"public_key": "foreign"}, time.Now().Add(-time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := CreateOrGet(ctx, source.Store, record); err != nil {
		t.Fatal(err)
	}
	registry := NewRegistry()
	handler := &admissionKVHandler{finalizingKVHandler: finalizingKVHandler{kind: KindPeer, source: source}, admission: ErrNotLocal}
	if err := registry.Register(source, handler); err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(registry, DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	refs, _, err := source.ScanDue(ctx, time.Now(), 10, "")
	if err != nil || len(refs) != 1 {
		t.Fatalf("refs=%v err=%v", refs, err)
	}
	processor.process(ctx, dispatchItem{source: source, ref: refs[0]})
	task, err := source.GetTask(ctx, record.DeletionID)
	if err != nil || task.Status != StatusQueued || task.LeaseToken != "" || handler.calls.Load() != 0 {
		t.Fatalf("foreign task=%+v, %v", task, err)
	}
	handler.admission = nil
	processor.process(ctx, dispatchItem{source: source, ref: refs[0]})
	if _, err := source.GetTask(ctx, record.DeletionID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("home did not finalize: %v", err)
	}
}

type deadlineInspectMetricsStore struct {
	storemetrics.Store
	remaining time.Duration
	err       error
}

func (s *deadlineInspectMetricsStore) Append(ctx context.Context, _ []storemetrics.Sample) error {
	if deadline, ok := ctx.Deadline(); ok {
		s.remaining = time.Until(deadline)
	}
	return s.err
}

func TestProcessorAppendMetricsUsesFiveSecondTimeoutAndLogsFailureKind(t *testing.T) {
	store := &deadlineInspectMetricsStore{err: context.DeadlineExceeded}
	processor := &Processor{metrics: store}
	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	processor.appendMetrics([]storemetrics.Sample{{Name: "test_metric", Value: 1}})
	if store.remaining < 4*time.Second || store.remaining > 6*time.Second {
		t.Fatalf("appendMetrics deadline remaining = %s, want ~5s", store.remaining)
	}
	if !strings.Contains(logs.String(), "pending deletion: metrics append failed") || !strings.Contains(logs.String(), "timeout=true") {
		t.Fatalf("appendMetrics log = %q", logs.String())
	}
}
