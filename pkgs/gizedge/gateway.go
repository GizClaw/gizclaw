package gizedge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw"
	rpcpb "github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/rpcproto"
	"github.com/GizClaw/gizclaw-go/pkgs/gizlog"
	"github.com/GizClaw/gizclaw-go/pkgs/gizmetrics"
	"github.com/GizClaw/gizclaw-go/pkgs/giznet"
	"github.com/GizClaw/gizclaw-go/pkgs/giznet/giztunnel"
	"github.com/GizClaw/gizclaw-go/pkgs/giznet/gizwebrtc"
)

var ErrGatewayOverCapacity = errors.New("edge: gateway over capacity")

const (
	gatewayPoolWarmUpstreams       = 4
	gatewayPoolWarmupTimeout       = 5 * time.Second
	gatewayPoolReplenishRetryDelay = time.Second
	gatewaySessionHandshakeTimeout = 10 * time.Second
	gatewaySessionEstablishTimeout = 30 * time.Second
	gatewaySessionMaxAttempts      = 2
	retiredEdgeTunnelServiceID     = 0x32
	// The first bounded set of admitted client associations gets enough receive
	// credit for a 1 MiB burst without exposing the 32 MiB upstream profile to
	// every public peer. This caps burst-profile receive credit at 256 MiB per
	// Edge.
	gatewayClientSCTPReceiveBufferSize = 4 * 1024 * 1024
	gatewayClientBurstSCTPLimit        = 64
)

type gatewayAdmissionContextKey struct{}

type Gateway struct {
	ctx    context.Context
	cancel context.CancelFunc
	cfg    Config

	listener *gizwebrtc.Listener
	// pool is the single-upstream compatibility view used by existing
	// in-package admission tests. Production routing uses pools and poolOrder.
	pool             *gatewayPool
	pools            map[giznet.PublicKey]*gatewayPool
	poolOrder        []*gatewayPool
	resolvePeerRoute func(context.Context, giznet.PublicKey) (*rpcpb.PeerAssignment, error)

	capacityMu sync.Mutex
	pending    int
	active     int
	burstSCTP  int

	admissionMu     sync.Mutex
	admissions      map[giznet.PublicKey][]*gatewayAdmission
	admissionNotify chan struct{}

	sessionMu      sync.Mutex
	sessions       map[*gatewaySession]struct{}
	deviceSessions map[giznet.PublicKey]int
	sessionWG      sync.WaitGroup
	acceptDone     chan struct{}
	closeOnce      sync.Once
}

type gatewayAdmission struct {
	gateway         *Gateway
	state           atomic.Int32
	timer           *time.Timer
	clientKey       giznet.PublicKey
	remoteAddr      string
	upstream        *gatewayUpstream
	releaseUpstream func()
	burstSCTP       bool
}

type gatewaySession struct {
	client  giznet.Conn
	logical *giztunnel.Conn
}

func newGateway(
	parent context.Context,
	cfg Config,
) (*Gateway, error) {
	ctx, cancel := context.WithCancel(parent)
	gateway := &Gateway{
		ctx:             ctx,
		cancel:          cancel,
		cfg:             cfg,
		admissions:      make(map[giznet.PublicKey][]*gatewayAdmission),
		admissionNotify: make(chan struct{}),
		sessions:        make(map[*gatewaySession]struct{}),
		acceptDone:      make(chan struct{}),
	}
	listener, err := (&gizwebrtc.ListenConfig{
		MetricsNodeRole:              "edge",
		MetricsPeerKind:              func(giznet.PublicKey) string { return "device" },
		ICEUDPAddr:                   cfg.WebRTC.Listen,
		PublicICEUDPAddr:             publicGatewayICEAddr(cfg.WebRTC.Endpoint),
		ICEUDPAddrIPv6:               cfg.WebRTC.ListenIPv6,
		PublicICEUDPAddrIPv6:         cfg.WebRTC.EndpointIPv6,
		ICELite:                      true,
		SecurityPolicy:               gatewayClientSecurityPolicy{},
		AggregateServices:            true,
		GatewaySCTPPeer:              gateway.allowBurstSCTP,
		GatewaySCTPReceiveBufferSize: gatewayClientSCTPReceiveBufferSize,
	}).Listen(cfg.KeyPair)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("edge: start gateway listener: %w", err)
	}
	upstreams, err := cfg.configuredUpstreams()
	if err != nil {
		_ = listener.Close()
		cancel()
		return nil, err
	}
	gateway.pools = make(map[giznet.PublicKey]*gatewayPool, len(upstreams))
	for index, upstream := range upstreams {
		upstreamCfg := cfg.withUpstream(upstream)
		configuredURL, urlErr := upstreamConfigURL(upstream, fmt.Sprintf("upstreams[%d]", index))
		if urlErr != nil {
			_ = listener.Close()
			cancel()
			return nil, urlErr
		}
		selector, selectorErr := newUpstreamRelaySelector(upstreamCfg)
		if selectorErr != nil {
			_ = listener.Close()
			cancel()
			return nil, selectorErr
		}
		pool := newGatewayPool(ctx, upstreamCfg, configuredURL, selector)
		gateway.pools[upstream.PublicKey] = pool
		gateway.poolOrder = append(gateway.poolOrder, pool)
		go pool.monitorLiveness()
	}
	var startupPool *gatewayPool
	var startupErrs []error
	for _, pool := range gateway.poolOrder {
		attemptCtx, attemptCancel := context.WithTimeout(ctx, upstreamDialTimeout)
		ensureErr := retryGatewayStartupRelay(attemptCtx, pool.ensureOne)
		attemptCancel()
		if ensureErr != nil {
			startupErrs = append(startupErrs, ensureErr)
			continue
		}
		startupPool = pool
		break
	}
	if startupPool == nil {
		_ = listener.Close()
		cancel()
		return nil, errors.Join(startupErrs...)
	}
	gateway.pool = startupPool
	warmCtx, warmCancel := context.WithTimeout(ctx, upstreamDialTimeout)
	err = retryGatewayStartupRelay(warmCtx, startupPool.warm)
	warmCancel()
	if err != nil {
		for _, pool := range gateway.poolOrder {
			_ = pool.Close()
		}
		_ = listener.Close()
		cancel()
		return nil, err
	}
	gateway.listener = listener
	gateway.capacityMu.Lock()
	gateway.recordCapacityMetricsLocked()
	gateway.capacityMu.Unlock()
	recordGatewayCapacityLimits(ctx, cfg.Gateway)
	go gateway.acceptLoop()
	return gateway, nil
}

func recordGatewayCapacityLimits(ctx context.Context, cfg GatewayConfig) {
	limits := []struct {
		resource string
		value    int
	}{
		{resource: "sessions", value: cfg.MaxSessions},
		{resource: "pending_handshakes", value: cfg.MaxPendingHandshakes},
		{resource: "upstreams", value: cfg.MaxUpstreams},
		{resource: "sessions_per_upstream", value: cfg.SessionsPerUpstream},
		{resource: "channels_per_upstream", value: cfg.ChannelsPerUpstream},
	}
	for _, limit := range limits {
		gizmetrics.SetGauge(ctx, metricEdgeCapacityLimit, float64(limit.value),
			gizmetrics.Label{Name: "resource", Value: limit.resource})
	}
}

func publicGatewayICEAddr(endpoint string) string {
	host, _, err := netSplitNumericHostPort("endpoint", endpoint)
	if err != nil {
		return ""
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.IsUnspecified() {
		return ""
	}
	return endpoint
}

func retryGatewayStartupRelay(ctx context.Context, operation func(context.Context) error) error {
	for {
		err := operation(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		var unavailable *upstreamRelaysUnavailableError
		if errors.Is(err, context.DeadlineExceeded) {
			continue
		}
		if !errors.As(err, &unavailable) || unavailable.retryAfter <= 0 {
			return err
		}
		timer := time.NewTimer(unavailable.retryAfter)
		select {
		case <-timer.C:
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return errors.Join(err, ctx.Err())
		}
	}
}

func (g *Gateway) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != gizwebrtc.SignalingPath || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		g.serveSignaling(w, r)
	})
}

func (g *Gateway) serveSignaling(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	requestRecorder := &gatewayStatusWriter{ResponseWriter: w}
	w = requestRecorder
	defer func() {
		result := "success"
		if requestRecorder.status < http.StatusOK || requestRecorder.status >= http.StatusMultipleChoices {
			result = "rejected"
			if requestRecorder.status == http.StatusServiceUnavailable {
				result = "over_capacity"
			}
		}
		labels := []gizmetrics.Label{{Name: "result", Value: result}}
		gizmetrics.AddCounter(r.Context(), metricEdgeRequests, 1, labels...)
		recordEdgeDuration(r.Context(), metricEdgeRequestDuration, started, labels...)
	}()
	var clientKey giznet.PublicKey
	if err := clientKey.UnmarshalText([]byte(r.Header.Get("X-Giznet-Public-Key"))); err != nil ||
		clientKey.IsZero() {
		writeGatewaySignalingError(w, http.StatusBadRequest, "invalid_public_key", false)
		return
	}
	admission, err := g.reserveAdmission()
	if err != nil {
		gizmetrics.AddCounter(r.Context(), metricEdgeAdmissionRejections, 1,
			gizmetrics.Label{Name: "reason", Value: "capacity"})
		writeGatewaySignalingError(w, http.StatusServiceUnavailable, "gateway_over_capacity", true)
		return
	}
	admission.clientKey = clientKey
	admission.remoteAddr = r.RemoteAddr
	r = r.WithContext(context.WithValue(r.Context(), gatewayAdmissionContextKey{}, admission))
	entry, release, err := g.acquirePeerUpstream(r.Context(), clientKey)
	if err != nil && !errors.Is(err, errPeerRouteDenied) {
		gizmetrics.AddCounter(r.Context(), metricEdgeAdmissionRejections, 1,
			gizmetrics.Label{Name: "reason", Value: "upstream_capacity"})
		admission.releasePending()
		writeGatewaySignalingError(w, http.StatusServiceUnavailable, "gateway_over_capacity", true)
		return
	}
	// A denied route has no upstream. Let the signaling handler verify the
	// offer before the gateway policy returns the standard peer_forbidden.
	admission.setUpstream(entry, release)
	recorder := &gatewayStatusWriter{ResponseWriter: w, upstream: entry}
	g.listener.SignalingHandler().ServeHTTP(recorder, r)
	if recorder.status < http.StatusOK || recorder.status >= http.StatusMultipleChoices {
		if recorder.status == http.StatusForbidden {
			gizmetrics.AddCounter(r.Context(), metricEdgeAdmissionRejections, 1,
				gizmetrics.Label{Name: "reason", Value: "peer_forbidden"})
		}
		admission.releasePending()
		return
	}
	admission.timer = time.AfterFunc(30*time.Second, admission.releasePending)
	if !g.enqueueAdmission(admission) {
		admission.releasePending()
	}
}

func writeGatewaySignalingError(w http.ResponseWriter, status int, name string, retry bool) {
	w.Header().Set("Content-Type", "application/json")
	if retry {
		w.Header().Set("Retry-After", "1")
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": name})
}

func (g *Gateway) reserveAdmission() (*gatewayAdmission, error) {
	if g == nil {
		return nil, ErrGatewayOverCapacity
	}
	g.capacityMu.Lock()
	defer g.capacityMu.Unlock()
	if g.ctx.Err() != nil ||
		g.pending >= g.cfg.Gateway.MaxPendingHandshakes ||
		g.pending+g.active >= g.cfg.Gateway.MaxSessions ||
		!g.canAcceptUpstream() {
		return nil, ErrGatewayOverCapacity
	}
	g.pending++
	admission := &gatewayAdmission{gateway: g}
	if g.burstSCTP < gatewayClientBurstSCTPLimit {
		g.burstSCTP++
		admission.burstSCTP = true
	}
	g.recordCapacityMetricsLocked()
	return admission, nil
}

func (g *Gateway) canAcceptUpstream() bool {
	for _, pool := range g.configuredPools() {
		if pool.canAccept() {
			return true
		}
	}
	return false
}

func (g *Gateway) configuredPools() []*gatewayPool {
	if g == nil {
		return nil
	}
	if len(g.poolOrder) != 0 {
		return g.poolOrder
	}
	if g.pool != nil {
		return []*gatewayPool{g.pool}
	}
	return nil
}

func (g *Gateway) recordCapacityMetricsLocked() {
	if g == nil {
		return
	}
	ctx := g.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	gizmetrics.SetGauge(ctx, metricEdgeAdmissionsPending, float64(g.pending))
	gizmetrics.SetGauge(ctx, metricEdgeSessionsActive, float64(g.active))
	gizmetrics.SetGauge(ctx, metricEdgeBurstSCTPActive, float64(g.burstSCTP))
}

func (g *Gateway) allowBurstSCTP(ctx context.Context, publicKey giznet.PublicKey) bool {
	admission, _ := ctx.Value(gatewayAdmissionContextKey{}).(*gatewayAdmission)
	return admission != nil && admission.gateway == g && admission.burstSCTP &&
		admission.clientKey == publicKey
}

func (a *gatewayAdmission) releaseBurstSCTPLocked() {
	if !a.burstSCTP {
		return
	}
	a.burstSCTP = false
	if a.gateway.burstSCTP > 0 {
		a.gateway.burstSCTP--
	}
}

func (a *gatewayAdmission) releasePending() {
	if a == nil || a.gateway == nil || !a.state.CompareAndSwap(0, 2) {
		return
	}
	a.gateway.capacityMu.Lock()
	if a.gateway.pending > 0 {
		a.gateway.pending--
	}
	a.releaseBurstSCTPLocked()
	a.gateway.recordCapacityMetricsLocked()
	a.gateway.capacityMu.Unlock()
	a.releasePool()
	a.gateway.removeAdmission(a)
}

func (a *gatewayAdmission) promote() bool {
	if a == nil || a.gateway == nil || !a.state.CompareAndSwap(0, 1) {
		return false
	}
	if a.timer != nil {
		a.timer.Stop()
	}
	a.gateway.capacityMu.Lock()
	if a.gateway.pending > 0 {
		a.gateway.pending--
	}
	a.gateway.active++
	a.gateway.recordCapacityMetricsLocked()
	a.gateway.capacityMu.Unlock()
	return true
}

func (a *gatewayAdmission) releaseActive() {
	if a == nil || a.gateway == nil || !a.state.CompareAndSwap(1, 2) {
		return
	}
	a.gateway.capacityMu.Lock()
	if a.gateway.active > 0 {
		a.gateway.active--
	}
	a.releaseBurstSCTPLocked()
	a.gateway.recordCapacityMetricsLocked()
	a.gateway.capacityMu.Unlock()
	a.releasePool()
}

func (a *gatewayAdmission) releasePool() {
	if a == nil || a.releaseUpstream == nil {
		return
	}
	release := a.releaseUpstream
	a.releaseUpstream = nil
	release()
}

func (a *gatewayAdmission) setUpstream(entry *gatewayUpstream, release func()) {
	a.upstream = entry
	a.releaseUpstream = release
}

func (g *Gateway) enqueueAdmission(admission *gatewayAdmission) bool {
	if g == nil || admission == nil || admission.clientKey.IsZero() ||
		admission.state.Load() != 0 || g.ctx.Err() != nil {
		return false
	}
	g.admissionMu.Lock()
	defer g.admissionMu.Unlock()
	if admission.state.Load() != 0 || g.ctx.Err() != nil {
		return false
	}
	g.admissions[admission.clientKey] = append(g.admissions[admission.clientKey], admission)
	g.signalAdmissionLocked()
	return true
}

func (g *Gateway) removeAdmission(target *gatewayAdmission) {
	if g == nil || target == nil || target.clientKey.IsZero() {
		return
	}
	g.admissionMu.Lock()
	queue := g.admissions[target.clientKey]
	for index, admission := range queue {
		if admission == target {
			queue = append(queue[:index], queue[index+1:]...)
			break
		}
	}
	if len(queue) == 0 {
		delete(g.admissions, target.clientKey)
	} else {
		g.admissions[target.clientKey] = queue
	}
	g.signalAdmissionLocked()
	g.admissionMu.Unlock()
}

func (g *Gateway) signalAdmissionLocked() {
	close(g.admissionNotify)
	g.admissionNotify = make(chan struct{})
}

func (g *Gateway) claimAdmission(clientKey giznet.PublicKey) (*gatewayAdmission, error) {
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	for {
		g.admissionMu.Lock()
		queue := g.admissions[clientKey]
		var admission *gatewayAdmission
		if len(queue) > 0 {
			admission = queue[0]
			queue = queue[1:]
			if len(queue) == 0 {
				delete(g.admissions, clientKey)
			} else {
				g.admissions[clientKey] = queue
			}
		}
		notify := g.admissionNotify
		g.admissionMu.Unlock()
		if admission != nil {
			if admission.promote() {
				return admission, nil
			}
			continue
		}
		select {
		case <-notify:
		case <-g.ctx.Done():
			return nil, g.ctx.Err()
		case <-timer.C:
			return nil, context.DeadlineExceeded
		}
	}
}

func (g *Gateway) acceptLoop() {
	defer close(g.acceptDone)
	for {
		client, err := g.listener.Accept()
		if err != nil {
			return
		}
		admission, err := g.claimAdmission(client.PublicKey())
		if err != nil {
			_ = client.Close()
			if g.ctx.Err() != nil {
				return
			}
			continue
		}
		g.sessionWG.Go(func() {
			defer admission.releaseActive()
			g.handleClient(client, admission)
		})
	}
}

func (g *Gateway) handleClient(client giznet.Conn, admission *gatewayAdmission) {
	if admission == nil {
		_ = client.Close()
		return
	}
	establishCtx, cancel := context.WithTimeout(g.ctx, gatewaySessionEstablishTimeout)
	defer cancel()
	for attempt := range gatewaySessionMaxAttempts {
		entry := admission.upstream
		if entry == nil {
			break
		}
		logical, sessionID, retry, redirect := g.openLogicalSession(establishCtx, client, admission, entry)
		if logical != nil {
			if attempt > 0 {
				slog.InfoContext(g.ctx, "gateway logical session alternate succeeded",
					"entry_id", entry.id,
					"attempt", attempt+1,
				)
			}
			g.bridgeLogicalSession(client, logical, entry.id, sessionID)
			return
		}
		if !retry || attempt+1 >= gatewaySessionMaxAttempts || establishCtx.Err() != nil {
			break
		}
		admission.releasePool()
		var alternate *gatewayUpstream
		var release func()
		var err error
		if redirect != nil {
			alternate, release, err = g.acquireRedirectUpstream(establishCtx, entry, redirect.ServerPublicKey)
		} else {
			alternate, release, err = g.acquirePeerUpstream(establishCtx, client.PublicKey())
		}
		if err != nil {
			break
		}
		admission.setUpstream(alternate, release)
		slog.InfoContext(g.ctx, "gateway logical session retry",
			"from_entry_id", entry.id,
			"to_entry_id", alternate.id,
			"attempt", attempt+2,
		)
	}
	_ = client.Close()
}

func (g *Gateway) openLogicalSession(
	ctx context.Context,
	client giznet.Conn,
	admission *gatewayAdmission,
	entry *gatewayUpstream,
) (*giztunnel.Conn, string, bool, *giztunnel.SessionRedirectError) {
	if entry == nil || entry.router == nil {
		return nil, "", false, nil
	}
	sessionID, err := giztunnel.NewSessionID()
	if err != nil {
		return nil, "", false, nil
	}
	ctx = gizlog.WithSessionID(gizlog.WithPeerPublicKey(ctx, client.PublicKey().String()), sessionID.String())
	handshakeCtx, cancelHandshake, completeHandshakeBudget := boundedAttemptContext(
		ctx,
		gatewaySessionHandshakeTimeout,
	)
	handshakeStarted := time.Now()
	slog.InfoContext(ctx, peerStreamLifecycleMessage,
		"component", "edge_gateway",
		"stage", "session_establishing",
		"result", "success",
		"tunnel_session_id", sessionID.String(),
		"peer_public_key", client.PublicKey().String(),
		"entry_id", entry.id,
	)
	logical, err := entry.router.Dial(
		handshakeCtx,
		giztunnel.SessionDeclaration{
			SessionID:       sessionID,
			ClientPublicKey: client.PublicKey(),
			RemoteAddr:      admission.remoteAddr,
			RTPAudio:        true,
		},
	)
	cancelHandshake()
	if err != nil {
		if redirect, ok := errors.AsType[*giztunnel.SessionRedirectError](err); ok {
			labels := []gizmetrics.Label{{Name: "result", Value: "redirected"}, {Name: "reason", Value: "peer_home"}}
			gizmetrics.AddCounter(g.ctx, metricEdgeSessionEstablishments, 1, labels...)
			recordEdgeDuration(g.ctx, metricEdgeSessionEstablishDuration, handshakeStarted, labels...)
			slog.InfoContext(ctx, peerStreamLifecycleMessage,
				"component", "edge_gateway", "stage", "session_redirected",
				"result", "redirected", "reason", "peer_home",
				"tunnel_session_id", sessionID.String(), "peer_public_key", client.PublicKey().String(),
				"entry_id", entry.id, "duration_ms", time.Since(handshakeStarted).Milliseconds(),
			)
			return nil, sessionID.String(), true, redirect
		}
		reason := preSessionHandshakeFailureCategory(err, completeHandshakeBudget)
		result := gatewaySessionEstablishmentResult(err, completeHandshakeBudget)
		labels := []gizmetrics.Label{{Name: "result", Value: result}, {Name: "reason", Value: reason}}
		gizmetrics.AddCounter(g.ctx, metricEdgeSessionEstablishments, 1, labels...)
		recordEdgeDuration(g.ctx, metricEdgeSessionEstablishDuration, handshakeStarted, labels...)
		slog.InfoContext(ctx, "gateway logical session establishment failed",
			"entry_id", entry.id,
			"reason", reason,
		)
		slog.InfoContext(ctx, peerStreamLifecycleMessage,
			"component", "edge_gateway",
			"stage", "terminal",
			"result", gatewaySessionEstablishmentResult(err, completeHandshakeBudget),
			"reason", reason,
			"last_stage", "session_establishing",
			"duration_ms", time.Since(handshakeStarted).Milliseconds(),
			"tunnel_session_id", sessionID.String(),
			"peer_public_key", client.PublicKey().String(),
			"entry_id", entry.id,
		)
		return nil, sessionID.String(), g.classifySessionHandshakeFailure(ctx, entry, err, completeHandshakeBudget), nil
	}
	labels := []gizmetrics.Label{{Name: "result", Value: "success"}, {Name: "reason", Value: "completed"}}
	gizmetrics.AddCounter(g.ctx, metricEdgeSessionEstablishments, 1, labels...)
	recordEdgeDuration(g.ctx, metricEdgeSessionEstablishDuration, handshakeStarted, labels...)
	slog.InfoContext(ctx, peerStreamLifecycleMessage,
		"component", "edge_gateway",
		"stage", "session_accepted",
		"result", "success",
		"tunnel_session_id", sessionID.String(),
		"peer_public_key", client.PublicKey().String(),
		"entry_id", entry.id,
		"duration_ms", time.Since(handshakeStarted).Milliseconds(),
	)
	return logical, sessionID.String(), false, nil
}

func preSessionHandshakeFailureCategory(err error, completeBudget bool) string {
	switch {
	case errors.Is(err, giztunnel.ErrSessionRejected):
		return "session_rejected"
	case errors.Is(err, giznet.ErrConnClosed):
		return "terminal_connection_failure"
	case isPreAcceptStreamClose(err):
		return "session_stream_closed"
	case completeBudget && isPreAcceptHandshakeTimeout(err):
		return "session_handshake_timeout"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "establishment_context_done"
	default:
		return "session_handshake_error"
	}
}

func boundedAttemptContext(
	ctx context.Context,
	timeout time.Duration,
) (context.Context, context.CancelFunc, bool) {
	deadline := time.Now().Add(timeout)
	completeBudget := true
	if parentDeadline, ok := ctx.Deadline(); ok && parentDeadline.Before(deadline) {
		deadline = parentDeadline
		completeBudget = false
	}
	attemptCtx, cancel := context.WithDeadline(ctx, deadline)
	return attemptCtx, cancel, completeBudget
}

func (g *Gateway) classifySessionHandshakeFailure(
	ctx context.Context,
	entry *gatewayUpstream,
	err error,
	completeBudget bool,
) bool {
	if ctx.Err() != nil || g.ctx.Err() != nil {
		return false
	}
	// A first-claim race can make the bootstrap Server reject this logical
	// session after another Server became the fixed owner. No application lane
	// is open yet, so one fresh route lookup is safe and does not replay work.
	if errors.Is(err, giztunnel.ErrSessionRejected) {
		return true
	}
	info := entry.conn.PeerInfo()
	if errors.Is(err, giznet.ErrConnClosed) || info != nil && info.State == giznet.PeerStateOffline {
		entry.pool.markFailed(entry, "terminal_connection_failure", true)
		return true
	}
	if isPreAcceptStreamClose(err) {
		entry.pool.markDraining(entry, "session_stream_closed")
		return true
	}
	if errors.Is(err, gizwebrtc.ErrServiceOpen) {
		entry.pool.markDraining(entry, "native_channel_open_error")
		return true
	}
	if completeBudget && isPreAcceptHandshakeTimeout(err) {
		entry.pool.markDraining(entry, "session_handshake_timeout")
		return true
	}
	return false
}

func isPreAcceptStreamClose(err error) bool {
	return errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe)
}

func isPreAcceptHandshakeTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (g *Gateway) bridgeLogicalSession(client giznet.Conn, logical *giztunnel.Conn, entryID uint64, sessionID string) {
	ctx := gizlog.WithSessionID(gizlog.WithPeerPublicKey(g.ctx, client.PublicKey().String()), sessionID)
	started := time.Now()
	slog.InfoContext(ctx, peerStreamLifecycleMessage,
		"component", "edge_gateway",
		"stage", "bridge_started",
		"result", "success",
		"tunnel_session_id", sessionID,
		"peer_public_key", client.PublicKey().String(),
		"entry_id", entryID,
	)
	session := &gatewaySession{client: client, logical: logical}
	g.addSession(session)
	defer g.removeSession(session)
	done := make(chan struct{})
	go g.enforceIdle(session, done)
	// RPC callers keep their channel open through response EOS. An initiator
	// close therefore cancels that request; delaying it would hide cancellation
	// from the authoritative Server while an SFU join is still pending.
	observation, err := giztunnel.BridgeWithServiceCancellation(client, logical, gizclaw.ServicePeerRPC)
	close(done)
	result, reason := gatewayBridgeLifecycleResult(observation, err)
	metricLabels := []gizmetrics.Label{{Name: "result", Value: result}, {Name: "reason", Value: reason}}
	gizmetrics.AddCounter(g.ctx, metricEdgeBridges, 1, metricLabels...)
	recordEdgeDuration(g.ctx, metricEdgeBridgeDuration, started, metricLabels...)
	attrs := []any{
		"component", "edge_gateway",
		"stage", "terminal",
		"result", result,
		"reason", reason,
		"last_stage", "bridge_started",
		"duration_ms", time.Since(started).Milliseconds(),
		"tunnel_session_id", sessionID,
		"peer_public_key", client.PublicKey().String(),
		"entry_id", entryID,
	}
	attrs = append(attrs, gatewayBridgeObservationAttrs(observation)...)
	slog.InfoContext(ctx, peerStreamLifecycleMessage,
		attrs...,
	)
}

const peerStreamLifecycleMessage = "gizclaw: peer stream lifecycle"

func gatewayBridgeLifecycleResult(observation giztunnel.BridgeObservation, err error) (string, string) {
	if observation.CapacityScope == "session" || observation.CapacityScope == "association" {
		return "transport_error", "channel_capacity_rejected"
	}
	if observation.OpenRejectionCount > 0 {
		return "transport_error", "bridge_error"
	}
	switch observation.ErrorClass {
	case "clean":
		return "success", "completed"
	case "context_canceled":
		return "canceled", "context_canceled"
	case "deadline_exceeded":
		return "timeout", "deadline_exceeded"
	case "eof", "closed", "connection_closed", "service_mux_closed":
		return "closed", "transport_closed"
	case "buffer_limit", "other":
		return "transport_error", "bridge_error"
	}
	return gatewayBridgeCompatibilityResult(err)
}

func gatewayBridgeCompatibilityResult(err error) (string, string) {
	switch {
	case err == nil:
		return "success", "completed"
	case errors.Is(err, context.Canceled):
		return "canceled", "context_canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout", "deadline_exceeded"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.ErrClosedPipe), errors.Is(err, giznet.ErrConnClosed):
		return "closed", "transport_closed"
	default:
		return "transport_error", "bridge_error"
	}
}

func gatewayBridgeObservationAttrs(observation giztunnel.BridgeObservation) []any {
	attrs := make([]any, 0, 24)
	if observation.Path != "" {
		attrs = append(attrs, "bridge_path", observation.Path)
	}
	if observation.Direction != "" {
		attrs = append(attrs, "bridge_direction", observation.Direction)
	}
	if observation.Phase != "" {
		attrs = append(attrs, "bridge_phase", observation.Phase)
	}
	if observation.ErrorClass != "" {
		attrs = append(attrs, "bridge_error_class", observation.ErrorClass)
	}
	if observation.OpenRejectionCount > 0 {
		attrs = append(attrs,
			"bridge_open_rejection_count", observation.OpenRejectionCount,
			"bridge_first_open_rejection_direction", observation.FirstOpenRejectionDirection,
			"bridge_first_open_rejection_class", observation.FirstOpenRejectionClass,
			"bridge_last_open_rejection_direction", observation.LastOpenRejectionDirection,
			"bridge_last_open_rejection_class", observation.LastOpenRejectionClass,
		)
	}
	if observation.CapacityScope == "session" || observation.CapacityScope == "association" {
		attrs = append(attrs,
			"bridge_capacity_scope", observation.CapacityScope,
			"bridge_active_channels", observation.ActiveChannels,
			"bridge_channel_limit", observation.ChannelLimit,
		)
	}
	return attrs
}

func gatewaySessionEstablishmentResult(err error, completeBudget bool) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), completeBudget && isPreAcceptHandshakeTimeout(err):
		return "timeout"
	case isPreAcceptStreamClose(err), errors.Is(err, giznet.ErrConnClosed):
		return "closed"
	default:
		return "transport_error"
	}
}

func (g *Gateway) enforceIdle(session *gatewaySession, done <-chan struct{}) {
	interval := min(g.cfg.Gateway.IdleTimeout/2, 30*time.Second)
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if time.Since(session.logical.LastActivity()) >= g.cfg.Gateway.IdleTimeout {
				_ = session.client.Close()
				_ = session.logical.Close()
				return
			}
		case <-done:
			return
		case <-g.ctx.Done():
			return
		}
	}
}

func (g *Gateway) addSession(session *gatewaySession) {
	key := session.client.PublicKey()
	g.sessionMu.Lock()
	defer g.sessionMu.Unlock()
	if _, exists := g.sessions[session]; exists {
		return
	}
	g.sessions[session] = struct{}{}
	if g.deviceSessions == nil {
		g.deviceSessions = make(map[giznet.PublicKey]int)
	}
	if g.deviceSessions[key] == 0 && g.cfg.deviceCount != nil {
		g.cfg.deviceCount.Add(1)
	}
	g.deviceSessions[key]++
}

func (g *Gateway) removeSession(session *gatewaySession) {
	key := session.client.PublicKey()
	g.sessionMu.Lock()
	if _, exists := g.sessions[session]; exists {
		g.deviceSessions[key]--
		if g.deviceSessions[key] == 0 {
			delete(g.deviceSessions, key)
			if g.cfg.deviceCount != nil {
				g.cfg.deviceCount.Add(-1)
			}
		}
	}
	delete(g.sessions, session)
	g.sessionMu.Unlock()
	_ = session.close()
}

func (g *Gateway) closeSessions() {
	g.sessionMu.Lock()
	sessions := make([]*gatewaySession, 0, len(g.sessions))
	for session := range g.sessions {
		sessions = append(sessions, session)
	}
	g.sessionMu.Unlock()
	var closeWG sync.WaitGroup
	for _, session := range sessions {
		closeWG.Go(func() { _ = session.close() })
	}
	closeWG.Wait()
}

func (s *gatewaySession) close() error {
	if s == nil {
		return nil
	}
	var err error
	if s.client != nil {
		err = errors.Join(err, s.client.Close())
	}
	if s.logical != nil {
		err = errors.Join(err, s.logical.Close())
	}
	return err
}

func (g *Gateway) Close() error {
	if g == nil {
		return nil
	}
	var closeErr error
	g.closeOnce.Do(func() {
		g.cancel()
		closeErr = errors.Join(closeErr, g.listener.Close())
		<-g.acceptDone
		g.releaseAdmissions()
		drained := make(chan struct{})
		go func() {
			g.sessionWG.Wait()
			close(drained)
		}()
		timer := time.NewTimer(g.cfg.Gateway.DrainTimeout)
		select {
		case <-drained:
			if !timer.Stop() {
				<-timer.C
			}
		case <-timer.C:
			g.closeSessions()
			<-drained
		}
		for _, pool := range g.configuredPools() {
			closeErr = errors.Join(closeErr, pool.Close())
		}
	})
	return closeErr
}

func (g *Gateway) releaseAdmissions() {
	g.admissionMu.Lock()
	var admissions []*gatewayAdmission
	for _, queue := range g.admissions {
		admissions = append(admissions, queue...)
	}
	g.admissions = make(map[giznet.PublicKey][]*gatewayAdmission)
	g.signalAdmissionLocked()
	g.admissionMu.Unlock()
	for _, admission := range admissions {
		admission.releasePending()
	}
}

type gatewayStatusWriter struct {
	http.ResponseWriter
	status   int
	upstream *gatewayUpstream
}

func (w *gatewayStatusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
		if w.upstream != nil && status >= http.StatusOK && status < http.StatusMultipleChoices {
			w.Header().Set("X-GizClaw-Gateway-Upstream", fmt.Sprintf("%d", w.upstream.id))
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *gatewayStatusWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

type gatewayClientSecurityPolicy struct{}

func (gatewayClientSecurityPolicy) AllowPeer(ctx context.Context, peer giznet.PeerAdmission) bool {
	admission, _ := ctx.Value(gatewayAdmissionContextKey{}).(*gatewayAdmission)
	return admission != nil && admission.clientKey == peer.PublicKey && admission.upstream != nil
}

func (gatewayClientSecurityPolicy) AllowService(_ giznet.PublicKey, service uint64) bool {
	switch service {
	case gizclaw.ServicePeerRPC,
		gizclaw.ServicePeerHTTP,
		gizclaw.ServicePeerOpenAI,
		gizclaw.ServiceAdminHTTP,
		gizclaw.EventStreamAgent:
		return true
	default:
		return false
	}
}

type gatewayPool struct {
	ctx         context.Context
	cfg         Config
	upstreamURL *url.URL
	relay       *upstreamRelaySelector
	newUpstream func(context.Context) (*gatewayUpstream, error)
	liveness    upstreamLivenessConfig

	mu         sync.Mutex
	entries    []*gatewayUpstream
	nextID     uint64
	growthDone chan struct{}
	closed     bool
	channels   atomic.Int64
}

type gatewayUpstream struct {
	id           uint64
	pool         *gatewayPool
	conn         giznet.Conn
	listener     giznet.Listener
	router       *giztunnel.Router
	relayAttempt *upstreamRelayAttempt
	icePair      *gizwebrtc.ICECandidatePairObservation

	active       int
	state        gatewayUpstreamState
	peakChannels atomic.Int64
	channels     atomic.Int64

	closing   atomic.Bool
	closeOnce sync.Once
}

type gatewayUpstreamState uint8

const (
	gatewayUpstreamSelectable gatewayUpstreamState = iota
	gatewayUpstreamDraining
	gatewayUpstreamFailed
)

func newGatewayPool(
	ctx context.Context,
	cfg Config,
	upstreamURL *url.URL,
	relay *upstreamRelaySelector,
) *gatewayPool {
	return &gatewayPool{ctx: ctx, cfg: cfg, upstreamURL: upstreamURL, relay: relay}
}

func (p *gatewayPool) ensureOne(ctx context.Context) error {
	entry, err := p.dial(ctx)
	if err != nil {
		return err
	}
	p.mu.Lock()
	if p.closed || p.contextErr() != nil {
		p.mu.Unlock()
		_ = entry.close()
		return giznet.ErrConnClosed
	}
	p.nextID++
	entry.id = p.nextID
	p.entries = append(p.entries, entry)
	p.recordMetricsLocked()
	p.mu.Unlock()
	logGatewayUpstreamICE(entry)
	return nil
}

func (p *gatewayPool) warm(ctx context.Context) error {
	p.mu.Lock()
	target := p.warmTarget()
	remaining := min(target-p.selectableCountLocked(), p.cfg.Gateway.MaxUpstreams-len(p.entries))
	p.mu.Unlock()
	if remaining <= 0 {
		return nil
	}

	warmCtx, cancel := context.WithTimeout(ctx, gatewayPoolWarmupTimeout)
	defer cancel()
	errs := make(chan error, remaining)
	var wg sync.WaitGroup
	for range remaining {
		wg.Go(func() {
			entry, err := p.dial(warmCtx)
			if err != nil {
				errs <- fmt.Errorf("edge: warm gateway upstream: %w", err)
				return
			}
			p.mu.Lock()
			if p.closed || p.contextErr() != nil ||
				p.selectableCountLocked() >= target || len(p.entries) >= p.cfg.Gateway.MaxUpstreams {
				p.mu.Unlock()
				_ = entry.close()
				return
			}
			p.nextID++
			entry.id = p.nextID
			p.entries = append(p.entries, entry)
			p.recordMetricsLocked()
			p.mu.Unlock()
			logGatewayUpstreamICE(entry)
		})
	}
	wg.Wait()
	close(errs)
	var err error
	for warmErr := range errs {
		err = errors.Join(err, warmErr)
	}
	return err
}

func (p *gatewayPool) warmTarget() int {
	return min(p.cfg.Gateway.MaxUpstreams, gatewayPoolWarmUpstreams)
}

func (p *gatewayPool) reserveWarmGrowthLocked() chan struct{} {
	if p.ctx == nil || p.closed || p.contextErr() != nil ||
		p.selectableCountLocked() >= p.warmTarget() ||
		len(p.entries) >= p.cfg.Gateway.MaxUpstreams || p.growthDone != nil {
		return nil
	}
	done := make(chan struct{})
	p.growthDone = done
	return done
}

func (p *gatewayPool) replenishWarm(done chan struct{}) {
	ctx := p.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	retryDelay := gatewayPoolReplenishRetryDelay
	for {
		p.mu.Lock()
		if p.growthDone != done || p.closed || p.contextErr() != nil {
			if p.growthDone == done {
				close(done)
				p.growthDone = nil
			}
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()

		growCtx, cancel := context.WithTimeout(ctx, gatewayPoolWarmupTimeout)
		entry, err := p.dial(growCtx)
		cancel()

		p.mu.Lock()
		if p.growthDone != done {
			p.mu.Unlock()
			if entry != nil {
				_ = entry.close()
			}
			return
		}
		if p.closed || p.contextErr() != nil {
			close(done)
			p.growthDone = nil
			p.mu.Unlock()
			if entry != nil {
				_ = entry.close()
			}
			return
		}
		if err == nil {
			if p.selectableCountLocked() >= p.warmTarget() ||
				len(p.entries) >= p.cfg.Gateway.MaxUpstreams {
				close(done)
				p.growthDone = nil
				p.mu.Unlock()
				_ = entry.close()
				return
			}
			p.nextID++
			entry.id = p.nextID
			p.entries = append(p.entries, entry)
			p.recordMetricsLocked()
			needsMore := p.selectableCountLocked() < p.warmTarget() && len(p.entries) < p.cfg.Gateway.MaxUpstreams
			close(done)
			if needsMore {
				done = make(chan struct{})
				p.growthDone = done
			} else {
				p.growthDone = nil
			}
			p.mu.Unlock()
			logGatewayUpstreamICE(entry)
			if needsMore {
				continue
			}
			return
		}
		p.mu.Unlock()

		slog.WarnContext(ctx, "edge: upstream redial failed",
			"upstream_kind", "gateway",
			"retry_in", retryDelay.String(),
			"error", err,
		)
		timer := time.NewTimer(retryDelay)
		retryDelay = min(retryDelay*2, upstreamRedialBackoffMaximum)
		select {
		case <-timer.C:
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
	}
}

func (p *gatewayPool) canAccept() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.contextErr() != nil {
		return false
	}
	for _, entry := range p.entries {
		if entry.state == gatewayUpstreamSelectable &&
			entry.active < p.cfg.Gateway.SessionsPerUpstream &&
			entry.hasChannelCapacity(p.cfg.Gateway.ChannelsPerUpstream) {
			return true
		}
	}
	return len(p.entries) < p.cfg.Gateway.MaxUpstreams
}

func (p *gatewayPool) acquire(ctx context.Context) (*gatewayUpstream, func(), error) {
	for {
		p.mu.Lock()
		if p.closed || p.contextErr() != nil {
			p.mu.Unlock()
			return nil, nil, giznet.ErrConnClosed
		}
		var selected *gatewayUpstream
		for _, entry := range p.entries {
			if entry.state != gatewayUpstreamSelectable ||
				entry.active >= p.cfg.Gateway.SessionsPerUpstream ||
				!entry.hasChannelCapacity(p.cfg.Gateway.ChannelsPerUpstream) {
				continue
			}
			if selected == nil || entry.active < selected.active {
				selected = entry
			}
		}
		// MaxUpstreams is a capacity ceiling, not a warm-pool target. Reuse a
		// healthy association until its configured session capacity is reached;
		// eagerly opening associations gives every cold SCTP path its own small
		// congestion window and makes modest bursts slower and more expensive.
		if selected != nil {
			selected.active++
			p.recordMetricsLocked()
			growthDone := p.reserveWarmGrowthLocked()
			p.mu.Unlock()
			if growthDone != nil {
				go p.replenishWarm(growthDone)
			}
			var once sync.Once
			return selected, func() {
				once.Do(func() { p.release(selected) })
			}, nil
		}
		if len(p.entries) >= p.cfg.Gateway.MaxUpstreams {
			p.mu.Unlock()
			return nil, nil, ErrGatewayOverCapacity
		}
		if p.growthDone != nil {
			growthDone := p.growthDone
			p.mu.Unlock()
			select {
			case <-growthDone:
				continue
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-p.contextDone():
				return nil, nil, giznet.ErrConnClosed
			}
		}
		growthDone := make(chan struct{})
		p.growthDone = growthDone
		p.mu.Unlock()
		dialCtx, cancelDial := p.dialContext(ctx)
		entry, err := p.dial(dialCtx)
		cancelDial()
		p.mu.Lock()
		if p.growthDone == growthDone {
			close(growthDone)
			p.growthDone = nil
		}
		if err != nil {
			p.mu.Unlock()
			return nil, nil, err
		}
		if p.closed || p.contextErr() != nil {
			p.mu.Unlock()
			_ = entry.close()
			return nil, nil, giznet.ErrConnClosed
		}
		p.nextID++
		entry.id = p.nextID
		p.entries = append(p.entries, entry)
		p.recordMetricsLocked()
		p.mu.Unlock()
		logGatewayUpstreamICE(entry)
	}
}

func logGatewayUpstreamICE(entry *gatewayUpstream) {
	if entry == nil {
		return
	}
	logUpstreamICE("gateway", fmt.Sprintf("%d", entry.id), entry.id, entry.relayAttempt, entry.icePair)
}

func logUpstreamICE(
	kind string,
	id string,
	epoch uint64,
	relayAttempt *upstreamRelayAttempt,
	pair *gizwebrtc.ICECandidatePairObservation,
) {
	if pair == nil {
		slog.Warn("edge: upstream ICE observation unavailable",
			"upstream_kind", kind,
			"upstream_id", id,
			"connection_epoch", epoch,
		)
		return
	}
	attrs := []any{
		"upstream_kind", kind,
		"upstream_id", id,
		"connection_epoch", epoch,
		"local_candidate_type", pair.Local.Type,
		"local_protocol", pair.Local.Protocol,
		"local_address_family", pair.Local.AddressFamily,
		"local_component", pair.Local.Component,
		"remote_candidate_type", pair.Remote.Type,
		"remote_protocol", pair.Remote.Protocol,
		"remote_address_family", pair.Remote.AddressFamily,
		"remote_component", pair.Remote.Component,
		"pair_state", pair.State,
		"nominated", pair.Nominated,
		"counters_supported", pair.CountersSupported,
		"packets_sent", pair.PacketsSent,
		"packets_received", pair.PacketsReceived,
		"bytes_sent", pair.BytesSent,
		"bytes_received", pair.BytesReceived,
		"current_rtt_seconds", pair.CurrentRoundTripTime,
		"requests_sent", pair.RequestsSent,
		"responses_received", pair.ResponsesReceived,
		"retransmissions_sent", pair.RetransmissionsSent,
		"retransmissions_received", pair.RetransmissionsReceived,
		"packets_discarded_on_send", pair.PacketsDiscardedOnSend,
		"bytes_discarded_on_send", pair.BytesDiscardedOnSend,
	}
	if relayAttempt != nil {
		attrs = append(attrs, "relay_member", relayAttempt.member)
	}
	slog.Info("edge: upstream ICE selected", attrs...)
}

func (p *gatewayPool) dialContext(ctx context.Context) (context.Context, func()) {
	if p == nil || p.ctx == nil {
		return ctx, func() {}
	}
	dialCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(p.ctx, cancel)
	return dialCtx, func() {
		stop()
		cancel()
	}
}

func (p *gatewayPool) contextDone() <-chan struct{} {
	if p == nil || p.ctx == nil {
		return nil
	}
	return p.ctx.Done()
}

func (p *gatewayPool) contextErr() error {
	if p == nil || p.ctx == nil {
		return nil
	}
	return p.ctx.Err()
}

func (p *gatewayPool) dial(ctx context.Context) (*gatewayUpstream, error) {
	if p.newUpstream != nil {
		entry, err := p.newUpstream(ctx)
		if err != nil {
			return nil, err
		}
		if entry == nil {
			return nil, errors.New("edge: nil gateway upstream")
		}
		entry.pool = p
		return entry, nil
	}
	conn, listener, relayAttempt, icePair, err := dialUpstream(ctx, p.cfg, p.upstreamURL, p.relay)
	if err != nil {
		return nil, err
	}
	channelConn, ok := conn.(giznet.ChannelConn)
	if !ok {
		_ = conn.Close()
		_ = listener.Close()
		return nil, errors.New("edge: gateway upstream does not support native channels")
	}
	entry := &gatewayUpstream{
		pool:         p,
		conn:         conn,
		listener:     listener,
		relayAttempt: relayAttempt,
		icePair:      icePair,
	}
	router, err := giztunnel.NewRouter(channelConn, giztunnel.Config{
		MaxChannelsPerSession:       p.cfg.Gateway.ChannelsPerSession,
		MaxChannels:                 p.cfg.Gateway.ChannelsPerUpstream,
		MaxPendingSessions:          p.cfg.Gateway.MaxPendingHandshakes,
		MaxBufferedBytes:            p.cfg.Gateway.SessionBufferBytes,
		MaxAssociationBufferedBytes: gizwebrtc.GatewaySCTPWriteBudgetSize,
		HandshakeTimeout:            gatewaySessionHandshakeTimeout,
		AggregateServices:           true,
		AllowRemoteService: func(_ giznet.PublicKey, service uint64) bool {
			return service != retiredEdgeTunnelServiceID
		},
		OnActiveChannels: entry.observeActiveChannels,
	})
	if err != nil {
		_ = conn.Close()
		_ = listener.Close()
		return nil, fmt.Errorf("edge: create gateway tunnel router: %w", err)
	}
	entry.router = router
	go entry.readPackets()
	return entry, nil
}

func (p *gatewayPool) release(entry *gatewayUpstream) {
	p.mu.Lock()
	if entry.active > 0 {
		entry.active--
	}
	closeEntry := entry.state != gatewayUpstreamSelectable && entry.active == 0
	if closeEntry {
		p.removeLocked(entry)
	}
	p.recordMetricsLocked()
	growthDone := p.reserveWarmGrowthLocked()
	p.mu.Unlock()
	if closeEntry {
		_ = entry.close()
	}
	if growthDone != nil {
		go p.replenishWarm(growthDone)
	}
}

func (p *gatewayPool) markDraining(entry *gatewayUpstream, reason string) bool {
	p.mu.Lock()
	if entry.state != gatewayUpstreamSelectable {
		p.mu.Unlock()
		return false
	}
	entry.state = gatewayUpstreamDraining
	closeEntry := entry.active == 0
	if closeEntry {
		p.removeLocked(entry)
	}
	p.recordMetricsLocked()
	growthDone := p.reserveWarmGrowthLocked()
	p.mu.Unlock()
	p.logTransition(entry, "draining", reason)
	if closeEntry {
		_ = entry.close()
	}
	if growthDone != nil {
		go p.replenishWarm(growthDone)
	}
	return true
}

func (p *gatewayPool) markFailed(entry *gatewayUpstream, reason string, relayFailure bool) bool {
	p.mu.Lock()
	if entry.state == gatewayUpstreamFailed {
		p.mu.Unlock()
		return false
	}
	entry.state = gatewayUpstreamFailed
	p.removeLocked(entry)
	p.recordMetricsLocked()
	growthDone := p.reserveWarmGrowthLocked()
	p.mu.Unlock()
	if relayFailure && !entry.closing.Load() && p.contextErr() == nil {
		entry.relayAttempt.reportFailure()
	}
	p.logTransition(entry, "failed", reason)
	_ = entry.close()
	if growthDone != nil {
		go p.replenishWarm(growthDone)
	}
	return true
}

func (p *gatewayPool) selectableCountLocked() int {
	count := 0
	for _, entry := range p.entries {
		if entry.state == gatewayUpstreamSelectable {
			count++
		}
	}
	return count
}

func (p *gatewayPool) logTransition(entry *gatewayUpstream, state, reason string) {
	ctx := p.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	slog.InfoContext(ctx, "gateway upstream transition",
		"entry_id", entry.id,
		"state", state,
		"reason", reason,
	)
}

func (p *gatewayPool) removeLocked(target *gatewayUpstream) {
	for i, entry := range p.entries {
		if entry == target {
			p.entries = append(p.entries[:i], p.entries[i+1:]...)
			return
		}
	}
}

func (p *gatewayPool) recordMetricsLocked() {
	if p == nil {
		return
	}
	counts := map[gatewayUpstreamState]int{
		gatewayUpstreamSelectable: 0,
		gatewayUpstreamDraining:   0,
		gatewayUpstreamFailed:     0,
	}
	activeSessions := 0
	for _, entry := range p.entries {
		counts[entry.state]++
		activeSessions += entry.active
	}
	ctx := p.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	states := []struct {
		state gatewayUpstreamState
		name  string
	}{{gatewayUpstreamSelectable, "selectable"}, {gatewayUpstreamDraining, "draining"}, {gatewayUpstreamFailed, "failed"}}
	for _, state := range states {
		gizmetrics.SetGauge(ctx, metricEdgeUpstreams, float64(counts[state.state]),
			gizmetrics.Label{Name: "state", Value: state.name})
	}
	gizmetrics.SetGauge(ctx, metricEdgeUpstreamSessions, float64(activeSessions))
	gizmetrics.SetGauge(ctx, metricEdgeTunnelChannels, float64(p.channels.Load()))
}

func (p *gatewayPool) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	entries := append([]*gatewayUpstream(nil), p.entries...)
	p.entries = nil
	p.recordMetricsLocked()
	if p.growthDone != nil {
		close(p.growthDone)
		p.growthDone = nil
	}
	p.mu.Unlock()
	errs := make([]error, len(entries))
	var closeWG sync.WaitGroup
	for i, entry := range entries {
		closeWG.Go(func() { errs[i] = entry.close() })
	}
	closeWG.Wait()
	return errors.Join(errs...)
}

// monitorLiveness probes every selectable upstream. A gateway upstream that
// stops answering is failed, which closes its tunnel sessions and replenishes
// the warm pool, instead of staying selectable for new admissions.
func (p *gatewayPool) monitorLiveness() {
	cfg := p.liveness.withDefaults()
	ticker := time.NewTicker(cfg.interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.contextDone():
			return
		case <-ticker.C:
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return
		}
		entries := make([]*gatewayUpstream, 0, len(p.entries))
		for _, entry := range p.entries {
			if entry.state == gatewayUpstreamSelectable && entry.conn != nil {
				entries = append(entries, entry)
			}
		}
		p.mu.Unlock()
		var wg sync.WaitGroup
		for _, entry := range entries {
			wg.Go(func() { p.probeUpstream(cfg, entry) })
		}
		wg.Wait()
	}
}

func (p *gatewayPool) probeUpstream(cfg upstreamLivenessConfig, entry *gatewayUpstream) {
	ctx := p.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	started := time.Now()
	err := cfg.check(ctx, entry.conn)
	if err == nil || entry.closing.Load() || p.contextErr() != nil {
		return
	}
	if errors.Is(err, errUpstreamSlow) {
		slog.InfoContext(ctx, "edge: upstream slow",
			"upstream_kind", "gateway",
			"upstream_id", fmt.Sprintf("%d", entry.id),
			"connection_epoch", entry.id,
			"probe_ms", time.Since(started).Milliseconds(),
			"error", err,
		)
		return
	}
	slog.WarnContext(ctx, "edge: upstream stalled",
		"upstream_kind", "gateway",
		"upstream_id", fmt.Sprintf("%d", entry.id),
		"connection_epoch", entry.id,
		"trigger", "periodic",
		"probe_ms", time.Since(started).Milliseconds(),
		"last_activity", upstreamLastActivity(entry.conn),
		"error", err,
	)
	if p.markFailed(entry, "liveness_probe_failed", true) {
		slog.WarnContext(ctx, "edge: upstream evicted",
			"upstream_kind", "gateway",
			"upstream_id", fmt.Sprintf("%d", entry.id),
			"connection_epoch", entry.id,
			"reason", "liveness_probe_failed",
		)
	}
}

func (e *gatewayUpstream) readPackets() {
	buf := make([]byte, 64*1024)
	for {
		protocol, n, err := e.conn.Read(buf)
		if err != nil {
			if e.closing.Load() || e.pool.contextErr() != nil {
				return
			}
			e.pool.markFailed(e, "terminal_packet_read", true)
			return
		}
		if protocol != giznet.ProtocolTunnelPacket {
			continue
		}
		if err := e.router.HandlePacket(buf[:n]); err != nil &&
			!errors.Is(err, giztunnel.ErrSessionNotFound) {
			continue
		}
	}
}

func (e *gatewayUpstream) hasChannelCapacity(limit int) bool {
	if e == nil {
		return false
	}
	if limit < 3 {
		return true
	}
	// active includes acquisitions that have not reached Router.Dial yet. Keep
	// three persistent slots for every such session so concurrent admissions
	// cannot all observe the same stale Router.ActiveChannels value.
	claimed := e.active * 3
	if e.router != nil {
		claimed = max(claimed, e.router.ActiveChannels())
	}
	return claimed <= limit-3
}

func (e *gatewayUpstream) observeActiveChannels(active int) {
	if e == nil {
		return
	}
	previous := e.channels.Swap(int64(active))
	if e.pool != nil {
		total := e.pool.channels.Add(int64(active) - previous)
		ctx := e.pool.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		gizmetrics.SetGauge(ctx, metricEdgeTunnelChannels, float64(max(0, total)))
	}
	peak := e.peakChannels.Load()
	for int64(active) > peak && !e.peakChannels.CompareAndSwap(peak, int64(active)) {
		peak = e.peakChannels.Load()
	}
	newPeak := int64(active) > peak
	limit := 0
	if e.pool != nil {
		limit = e.pool.cfg.Gateway.ChannelsPerUpstream
	}
	if active == 0 || newPeak && (active == limit || active%1024 == 0) {
		slog.Info("edge: gateway tunnel channel usage",
			"entry_id", e.id,
			"active_channels", active,
			"peak_active_channels", e.peakChannels.Load(),
		)
	}
}

func (e *gatewayUpstream) close() error {
	if e == nil {
		return nil
	}
	var err error
	e.closeOnce.Do(func() {
		e.closing.Store(true)
		if e.router != nil {
			err = errors.Join(err, e.router.Close())
		}
		if e.conn != nil {
			err = errors.Join(err, e.conn.Close())
		}
		if e.listener != nil {
			err = errors.Join(err, e.listener.Close())
		}
	})
	return err
}

var _ io.Writer = (*gatewayStatusWriter)(nil)
