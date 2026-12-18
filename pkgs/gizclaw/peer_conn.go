package gizclaw

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/audio/codec/opus"
	"github.com/GizClaw/gizclaw-go/pkgs/audio/codecconv"
	"github.com/GizClaw/gizclaw-go/pkgs/audio/packet"
	"github.com/GizClaw/gizclaw-go/pkgs/audio/pcm"
	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/adminhttp"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/apitypes"
	eventpb "github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/eventproto"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/ai/peergenx"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/ai/workflow/agents/sfu"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/runtime/agenthost"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/runtime/peerresource"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/runtime/peertelemetry"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/system/runtimeprofile"
	"github.com/GizClaw/gizclaw-go/pkgs/gizlog"
	"github.com/GizClaw/gizclaw-go/pkgs/giznet"
	"github.com/GizClaw/gizclaw-go/pkgs/giznet/giztunnel"
	"github.com/GizClaw/gizclaw-go/pkgs/giznet/opusmedia"
	"golang.org/x/sync/errgroup"
)

var (
	ErrNilPeerConn          = errors.New("gizclaw: nil peer conn")
	ErrNilPeerConnTransport = errors.New("gizclaw: nil peer conn transport")
	ErrNilPeerConnService   = errors.New("gizclaw: nil peer conn service")
	ErrNilPeerConnMixer     = errors.New("gizclaw: nil peer conn mixer")
	ErrPeerConnRetiring     = errors.New("gizclaw: peer conn retiring")
)

const (
	inputRouteReloadedCode    = "INPUT_ROUTE_RELOADED"
	inputRouteReloadedMessage = "input route reloaded"
	peerConnMixerFormat       = pcm.L16Mono16K
	peerConnOpusFrameDuration = 20 * time.Millisecond
	// peerConnOpusComplexity trades some speech quality for lower downlink CPU.
	// BenchmarkPeerConnOpusComplexity (libopus 1.5.2, 76 s Mandarin, M4 Max)
	// measured about 65% less encoder CPU at 2 than 10; see
	// guides/zh/developing/gizclaw/peer/conn.md for the quality comparison.
	// SILK retains delayed decision at 2 but omits warped LPC analysis.
	peerConnOpusComplexity          = 2
	peerConnPacingBufferTarget      = 500 * time.Millisecond
	peerConnPacingMaxRecoveryPerPkt = 5 * time.Millisecond
	peerConnPacingMinimumPeriod     = peerConnOpusFrameDuration - peerConnPacingMaxRecoveryPerPkt
	peerConnPacingSteadyPeriod      = peerConnOpusFrameDuration
	peerConnTelemetryQueueSize      = 32
	peerConnRuntimeStopTimeout      = 2 * time.Second
	peerDeviceInfoRefreshTimeout    = 10 * time.Second
	// peerConnInputAbortTimeout bounds how long a denied-turn abort may wait for
	// input-queue capacity. The abort holds agentInputMu, so an unbounded wait
	// would block teardown and later input transitions behind a flooding peer.
	peerConnInputAbortTimeout    = 2 * time.Second
	peerEventStreamAcceptTimeout = 10 * time.Second
	maxDeniedInputStreams        = 256
)

var peerConnTelemetryShutdownTimeout = 2 * time.Second

// PeerConn is the in-memory runtime for one active peer connection.
// It wraps the existing PeerService bundle and serves one live conn at a time.
type PeerConn struct {
	Conn            giznet.Conn
	Service         *PeerService
	ServerPublicKey giznet.PublicKey

	closeOnce               sync.Once
	agentHost               *agenthost.Service
	agentInput              peerAgentInput
	agentInputMu            sync.Mutex
	events                  *peerStreamEventBroker
	inputAccessMu           sync.Mutex
	permissions             peerInputPermissions
	deniedInputStreams      map[string]struct{}
	acceptedInputStreams    map[string]eventpb.StreamKind
	deniedAudioInput        bool
	deniedAudioStream       string
	deniedAudioSFU          bool
	acceptedAudioInput      bool
	acceptedAudioStream     string
	acceptedAudioSFU        bool
	acceptedAudioWorkspace  string
	acceptedAudioRevision   uint64
	sfuDroppedPackets       atomic.Uint64
	mediaReader             atomic.Pointer[opusmedia.PacketReader]
	mediaReaderMu           sync.Mutex // Coordinates installation/mode only; never spans I/O, native work, or a pump fence.
	audioInputMode          atomic.Uint32
	telemetryStatusMu       *sync.Mutex
	serverGenX              *peergenx.Service
	mixer                   *pcm.Mixer
	opusWriteMu             sync.Mutex
	rpc                     *rpcServer
	audioPacing             <-chan time.Time
	runtimeStopTimeout      time.Duration
	eventAcceptTimeout      time.Duration
	closed                  atomic.Bool
	retiring                atomic.Bool
	registration            atomic.Pointer[runtimeprofile.Registration]
	tunnelRouter            *giztunnel.Router
	streamLifecycle         *peerStreamLifecycle
	streamLifecycleDisabled bool
}

type peerAgentInput interface {
	agenthost.StreamSource
	agenthost.InputPusher
	Close() error
}

type peerConnInputPusher struct {
	peer  *PeerConn
	input peerAgentInput
}

func (p peerConnInputPusher) Push(ctx context.Context, chunk *genx.MessageChunk) error {
	if p.peer == nil || p.input == nil {
		return agenthost.ErrNoActiveInput
	}
	p.peer.agentInputMu.Lock()
	defer p.peer.agentInputMu.Unlock()
	if p.peer.isRetiring() {
		return ErrPeerConnRetiring
	}
	return p.input.Push(ctx, chunk)
}

// CreateAudioTrack creates a writable audio track on the peer mixer.
// The mixer itself is intentionally kept private to PeerConn.
func (h *PeerConn) CreateAudioTrack(opts ...pcm.TrackOption) (pcm.Track, *pcm.TrackCtrl, error) {
	if h.isRetiring() {
		return nil, nil, ErrPeerConnRetiring
	}
	mx, err := h.audioMixer()
	if err != nil {
		return nil, nil, err
	}
	return mx.CreateTrack(opts...)
}

// serve proxies to the existing PeerService implementation for one live conn.
func (h *PeerConn) serve() error {
	if h == nil {
		return ErrNilPeerConn
	}
	if h.Conn == nil {
		return ErrNilPeerConnTransport
	}
	if h.Service == nil {
		return ErrNilPeerConnService
	}
	if err := h.Service.validateServices(); err != nil {
		return err
	}
	if h.streamLifecycle == nil && !h.streamLifecycleDisabled {
		h.streamLifecycle = newPeerStreamLifecycle(slog.Default(), "", h.Conn.PublicKey().String())
		h.streamLifecycleDisabled = h.streamLifecycle == nil
	}
	if h.Service.manager.allowActivePeerRole(
		h.logContext(),
		h.Conn.PublicKey(),
		apitypes.PeerRoleEdgeNode,
	) {
		return h.serveEdgeNode()
	}
	h.initEvents()
	eventListener := h.Conn.ListenService(EventStreamAgent)
	if eventListener == nil {
		_ = h.close()
		return errPeerEventStreamClosed
	}
	defer func() { _ = eventListener.Close() }()
	eventStream, err := h.acceptMandatoryEventStream(eventListener)
	if err != nil {
		_ = h.close()
		return err
	}
	h.streamLifecycle.eventStreamAccepted()
	unsubscribeEvent, err := h.events.Subscribe(eventStream)
	if err != nil {
		_ = eventStream.Close()
		_ = h.close()
		return err
	}
	oldConn, err := h.Service.activateConn(h.logContext(), h.Conn)
	if err != nil {
		unsubscribeEvent()
		_ = eventStream.Close()
		_ = h.close()
		return err
	}
	defer h.Service.manager.SetPeerDown(h.Conn.PublicKey(), h.Conn)
	if oldConn != nil {
		_ = oldConn.Close()
	}
	h.init()
	if !h.Service.manager.RegisterPeerRetirer(h.Conn.PublicKey(), h.Conn, &h.retiring, func() {
		h.retiring.Store(true)
		h.registration.Store(nil)
	}) {
		_ = h.close()
		return ErrPeerConnRetiring
	}
	if h.events != nil {
		_ = h.Service.manager.SetPeerEventBroker(
			h.Conn.PublicKey(),
			h.Conn,
			h.events,
		)
	}
	if h.agentHost != nil {
		_ = h.Service.manager.SetPeerRunStatus(h.Conn.PublicKey(), h.Conn, h.agentHost.Status)
	}

	var g errgroup.Group
	g.Go(h.serveService)
	g.Go(h.servePackets)
	g.Go(h.serveRPC)
	g.Go(h.serveEdgeRPC)
	g.Go(h.serveOpenAI)
	g.Go(func() error {
		ctx, cancel := context.WithTimeout(h.logContext(), peerDeviceInfoRefreshTimeout)
		defer cancel()
		if _, _, err := h.Service.manager.RefreshPeer(ctx, h.Conn.PublicKey()); err != nil {
			slog.DebugContext(ctx, "peer device info refresh failed", "peer_public_key", h.Conn.PublicKey().String(), "error", err)
		}
		return nil
	})
	g.Go(func() error {
		defer func() { _ = h.close() }()
		defer unsubscribeEvent()
		defer func() { _ = eventStream.Close() }()
		return h.readEventStream(eventStream)
	})
	g.Go(func() error { return h.rejectDuplicateEventStreams(eventListener) })
	err = g.Wait()
	if err != nil {
		_ = h.close()
	}
	return err
}

func (h *PeerConn) acceptMandatoryEventStream(listener giznet.ServiceListener) (net.Conn, error) {
	type acceptResult struct {
		stream net.Conn
		err    error
	}
	result := make(chan acceptResult, 1)
	go func() {
		stream, err := listener.Accept()
		result <- acceptResult{stream: stream, err: err}
	}()
	timeout := h.eventAcceptTimeout
	if timeout <= 0 {
		timeout = peerEventStreamAcceptTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case accepted := <-result:
		return accepted.stream, accepted.err
	case <-timer.C:
		_ = listener.Close()
		_ = h.close()
		return nil, fmt.Errorf(
			"%w: timed out after %s",
			errPeerEventStreamClosed,
			timeout,
		)
	}
}

func (h *PeerConn) serveEdgeNode() error {
	if err := h.Service.manager.activateEdgeTransport(h.logContext(), h.Conn); err != nil {
		_ = h.close()
		return err
	}
	defer h.Service.manager.setEdgeTransportDown(h.Conn.PublicKey(), h.Conn)
	if _, err := h.initEdgeTunnelRouter(); err != nil {
		_ = h.close()
		return err
	}
	var g errgroup.Group
	g.Go(func() error {
		defer func() { _ = h.close() }()
		return h.Service.serveEdgePublicWithRetiring(h.Conn, h.isRetiring)
	})
	g.Go(h.serveEdgeRPC)
	g.Go(h.serveEdgeTunnel)
	g.Go(h.serveEdgePackets)
	return g.Wait()
}

func (h *PeerConn) serveEdgePackets() error {
	buf := make([]byte, 64*1024)
	for {
		protocol, n, err := h.Conn.Read(buf)
		if err != nil {
			if isPeerServiceClosed(err) || errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if protocol != giznet.ProtocolTunnelPacket {
			continue
		}
		if err := h.tunnelRouter.HandlePacket(buf[:n]); err != nil &&
			!errors.Is(err, giztunnel.ErrSessionNotFound) {
			slog.WarnContext(h.logContext(), "gizclaw: edge tunnel packet ignored", "error", err)
		}
	}
}

func (h *PeerConn) serveService() error {
	defer func() {
		_ = h.close()
	}()
	return h.Service.serveActiveConn(h.Conn, h.isRetiring)
}

func (h *PeerConn) servePackets() error {
	if _, err := h.audioMixer(); err != nil {
		return err
	}
	var g errgroup.Group
	g.Go(func() error {
		h.streamMixedAudioLoop()
		return nil
	})
	g.Go(func() error {
		defer func() { _ = h.close() }()
		return h.serveDirectPackets()
	})
	return g.Wait()
}

func (h *PeerConn) serveRPC() error {
	listener := h.Conn.ListenService(ServicePeerRPC)
	defer func() {
		_ = listener.Close()
	}()
	server := h.rpcServer()
	for {
		stream, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		if h.isRetiring() {
			_ = stream.Close()
			continue
		}
		go handleRPCStream(stream, server.Handle)
	}
}

func (h *PeerConn) serveEdgeRPC() error {
	if h == nil || h.Service == nil || h.Service.manager == nil || h.Service.manager.PeerRoutes == nil {
		return nil
	}
	listener := h.Conn.ListenService(ServiceEdgeRPC)
	defer func() {
		_ = listener.Close()
	}()
	server := &edgeRPCServer{infraActivity: h.Service.infraFlowCounters.EdgeObserver(h.Conn.PublicKey().String()), callerPublicKey: h.Conn.PublicKey().String(), routes: h.Service.manager.PeerRoutes, apiKeys: h.Service.apiKeys, isPeerRetiring: h.isRetiring,
		notifications:       h.Service.manager,
		resolveSignedBearer: h.Service.resolveSignedPeerAccess,
		authorizeNotification: func(ctx context.Context) bool {
			return !h.isRetiring() && h.Service.manager.allowActivePeerRole(ctx, h.Conn.PublicKey(), apitypes.PeerRoleEdgeNode)
		},
	}
	for {
		stream, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		if h.isRetiring() {
			_ = stream.Close()
			continue
		}
		go handleRPCStream(stream, server.Handle)
	}
}

func handleRPCStream(stream net.Conn, handle func(net.Conn) error) {
	defer func() {
		_ = stream.Close()
	}()
	_ = handle(stream)
}

func (h *PeerConn) init() {
	h.initEvents()
	h.initMixer()
	h.initPeerGenX()
	h.initAgentHost()
	h.initRPC()
}

func (h *PeerConn) initEvents() {
	if h != nil && h.events == nil {
		h.events = newPeerStreamEventBroker()
	}
}

func (h *PeerConn) initRPC() {
	if h == nil || h.rpc != nil {
		return
	}
	h.rpc = &rpcServer{sessionID: gizlog.SessionID(h.logContext())}
	h.rpc.isPeerRetiring = h.isRetiring
	h.rpc.onPeerRetiring = h.retire
	h.rpc.onPeerDeleted = func() {
		_ = h.close()
	}
	if h.Service != nil && h.Service.manager != nil {
		manager, conn := h.Service.manager, h.Conn
		h.rpc.isCallerActive = func() bool {
			if conn == nil || h.isRetiring() {
				return false
			}
			active, ok := manager.Peer(conn.PublicKey())
			return ok && active == conn
		}
		h.rpc.peer = h.Service.manager.Peers
		h.rpc.peerRun = h.Service.manager.PeerRun
		h.rpc.peerRunRuntime = h.agentHost
		h.rpc.serverGenX = h.serverGenX
		h.rpc.speechLimits = h.Service.manager.SpeechLimits
		h.rpc.serverResources = h.peerResources()
		h.rpc.registrations = h.Service.manager.RuntimeProfiles
		h.rpc.apiKeys = h.Service.apiKeys
		h.rpc.validateAPIKeyOwner = h.Service.validateAPIKeyOwner
		h.rpc.deletePeerSelf = func(ctx context.Context) error {
			return h.Service.manager.deleteActivePeer(ctx, h.Conn.PublicKey(), h.Conn, h.beginRetiring)
		}
		h.rpc.onPeerRetiring = nil
		h.rpc.onRegistration = func(registration runtimeprofile.Registration) {
			if h.Conn == nil {
				return
			}
			accepted := h.Service.manager.setPeerRegistrationIfActive(h.Conn.PublicKey(), h.Conn, registration, func() bool {
				if h.isRetiring() {
					return false
				}
				h.registration.Store(&registration)
				return true
			})
			if !accepted {
				h.registration.CompareAndSwap(&registration, nil)
			}
		}
	}
	if h.Conn != nil {
		h.rpc.callerPublicKey = h.Conn.PublicKey()
		if info := h.Conn.PeerInfo(); info != nil && info.Endpoint != nil {
			h.rpc.registrationSource = info.Endpoint.String()
		}
	}
}

func (h *PeerConn) rpcServer() *rpcServer {
	h.initMixer()
	h.initPeerGenX()
	h.initAgentHost()
	h.initRPC()
	return h.rpc
}

func (h *PeerConn) initMixer() {
	if h == nil {
		return
	}
	if h.mixer == nil {
		h.mixer = pcm.NewMixer(peerConnMixerFormat)
	}
}

func (h *PeerConn) initAgentHost() {
	if h == nil || h.agentHost != nil || h.Conn == nil || h.Service == nil || h.Service.manager == nil {
		return
	}
	manager := h.Service.manager
	if manager.AgentHost == nil || manager.PeerRun == nil {
		return
	}
	resources := h.peerResources()
	h.agentInput = newPeerRealtimeSourceWithRouteReplacement(h.streamLifecycle, h.replaceAudioInputRoute)
	host := newPeerAgentHost(
		manager.AgentHost,
		resources,
		h.serverGenX,
		h.ownerGenX,
		manager.GraphStateDB,
		manager.MemoryRoot,
		manager.MemoryStores,
		sfu.Factory{Config: manager.SFU, Bindings: manager.sfuBindings()},
	)
	h.agentHost = &agenthost.Service{
		Host:           host,
		PeerRun:        manager.PeerRun,
		PublicKey:      h.Conn.PublicKey(),
		SessionID:      gizlog.SessionID(h.logContext()),
		RuntimeProfile: h.currentRuntimeProfile,
		ValidateWorkspaceSelection: func(ctx context.Context, name string) (string, error) {
			canonicalName, rpcErr := resources.ValidateRunWorkspaceSelection(ctx, name)
			if rpcErr != nil {
				return "", errors.New(rpcErr.Message)
			}
			return canonicalName, nil
		},
		AllowRestrictedReload: func(ctx context.Context, workspaceName string) bool {
			return manager.allowSFURestrictedReload(ctx, h.Conn.PublicKey(), workspaceName)
		},
		Source: h.agentInput,
		Consumer: peerAgentOutput{
			Events:        h.events,
			Tracks:        h,
			Packets:       h.writeLocalOpusPacket,
			Logger:        slog.Default(),
			PeerPublicKey: h.Conn.PublicKey().String(),
			WorkspaceName: func(ctx context.Context) string {
				workspaceName, _ := h.currentInputWorkspace(ctx)
				return workspaceName
			},
			Lifecycle:         h.streamLifecycle,
			LifecycleDisabled: h.streamLifecycleDisabled,
		},
		OnConsumerError: h.broadcastAgentOutputError,
		OnStatusChanged: func() { manager.refreshPeerRunPresence(h.Conn.PublicKey(), h.Conn) },
	}
	if h.rpc != nil {
		h.rpc.peerRunRuntime = h.agentHost
	}
}

func (h *PeerConn) replaceAudioInputRoute(_ context.Context, route peerAudioInputRoute) error {
	if h == nil || route.streamID == "" {
		return nil
	}
	h.inputAccessMu.Lock()
	delete(h.acceptedInputStreams, route.streamID)
	if h.acceptedAudioStream == route.streamID {
		h.acceptedAudioInput = false
		h.acceptedAudioStream = ""
		h.acceptedAudioSFU = false
		h.acceptedAudioWorkspace = ""
	}
	h.inputAccessMu.Unlock()
	if h.events == nil {
		return errPeerEventStreamClosed
	}
	if err := h.events.Broadcast(peerAudioInputRouteReloadedEvent(route)); err != nil {
		// The Event stream is mandatory. Close the underlying Peer transport
		// immediately, but let serve() perform the full PeerConn cleanup: this
		// callback runs inside an AgentHost transition, so calling h.close()
		// synchronously here would recursively wait for that same transition.
		h.closed.Store(true)
		if h.Conn != nil {
			_ = h.Conn.Close()
		}
		return err
	}
	return nil
}

func peerAudioInputRouteReloadedEvent(route peerAudioInputRoute) *eventpb.PeerEvent {
	return &eventpb.PeerEvent{
		Version: eventpb.Version,
		Type:    eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
		Payload: &eventpb.PeerEvent_Eos{Eos: &eventpb.StreamEnd{
			StreamId: route.streamID,
			Kind:     eventpb.StreamKind_STREAM_KIND_AUDIO,
			Label:    "user",
			MimeType: canonicalAudioMIMEType(route.mimeType),
			Error: &eventpb.EventError{
				Code:      inputRouteReloadedCode,
				Message:   inputRouteReloadedMessage,
				Retryable: true,
			},
		}},
	}
}

func (h *PeerConn) initPeerGenX() {
	if h == nil || h.serverGenX != nil || h.Conn == nil || h.Service == nil || h.Service.manager == nil {
		return
	}
	manager := h.Service.manager
	if manager.Models == nil || manager.Voices == nil || manager.Credentials == nil || manager.ProviderTenants == nil {
		return
	}
	resources := h.peerResources()
	h.serverGenX = peergenx.New(peergenx.Service{
		Usage: manager.usageRecorder(h.Conn.PublicKey()),
		Authorize: manager.quotaAuthorizer(h.Conn.PublicKey(), func(context.Context) (apitypes.RuntimeProfile, error) {
			if selected := h.currentRuntimeProfile(); selected != nil {
				return *selected, nil
			}
			return apitypes.RuntimeProfile{}, errors.New("RuntimeProfile is unavailable")
		}),
		Peer:            h.Conn,
		ReportedKV:      manager.PeerRun,
		Models:          resources,
		Voices:          resources,
		Credentials:     manager.Credentials,
		ProviderTenants: manager.ProviderTenants,
		AudioOutput:     agenthost.MixerOutput{Tracks: h},
	})
	if h.rpc != nil {
		h.rpc.serverGenX = h.serverGenX
	}
}

func (h *PeerConn) peerResources() *peerresource.Server {
	if h == nil || h.Conn == nil || h.Service == nil || h.Service.manager == nil {
		return nil
	}
	manager := h.Service.manager
	resources := &peerresource.Server{
		Caller:         h.Conn.PublicKey(),
		Peers:          manager.Peers,
		Firmwares:      manager.Firmwares,
		Workspaces:     manager.Workspaces,
		Workflows:      manager.Workflows,
		Models:         manager.Models,
		Voices:         manager.Voices,
		Contacts:       manager.Contacts,
		Friends:        manager.Friends,
		FriendGroups:   manager.FriendGroups,
		Tools:          manager.Tools,
		ToolCatalog:    manager.ToolCatalog,
		Profiles:       manager.Peers,
		RuntimeProfile: h.currentRuntimeProfile,
	}
	if manager.RuntimeProfiles != nil {
		resources.Index = manager.RuntimeProfiles.RuntimeIndex()
	}
	return resources
}

func (h *PeerConn) currentRuntimeProfile() *apitypes.RuntimeProfile {
	if h == nil || h.Service == nil || h.Service.manager == nil || h.Service.manager.RuntimeProfiles == nil {
		return nil
	}
	registration := h.registration.Load()
	if registration == nil {
		return nil
	}
	profile, err := h.Service.manager.RuntimeProfiles.ResolveOwnerProfile(h.logContext(), h.Conn.PublicKey().String())
	if err != nil {
		return nil
	}
	return &profile
}

func (h *PeerConn) ownerRuntimeProfile(ctx context.Context, owner string) (apitypes.RuntimeProfile, error) {
	if h == nil || h.Service == nil || h.Service.manager == nil {
		return apitypes.RuntimeProfile{}, errors.New("gizclaw: manager is not configured")
	}
	return h.Service.manager.runtimeProfileForOwner(ctx, owner)
}

func (h *PeerConn) ownerGenX(ctx context.Context, owner string) (*peergenx.Service, error) {
	if h == nil || h.Service == nil || h.Service.manager == nil {
		return nil, errors.New("gizclaw: manager is not configured")
	}
	return h.Service.manager.ownerGenX(ctx, owner)
}

func (h *PeerConn) audioMixer() (*pcm.Mixer, error) {
	if h == nil {
		return nil, ErrNilPeerConn
	}
	if h.mixer == nil {
		return nil, ErrNilPeerConnMixer
	}
	return h.mixer, nil
}

func (h *PeerConn) close() error {
	if h == nil {
		return nil
	}
	var closeErr error
	h.closeOnce.Do(func() {
		h.closed.Store(true)
		if h.tunnelRouter != nil {
			closeErr = errors.Join(closeErr, h.tunnelRouter.Close())
		}
		if h.Conn != nil {
			if err := h.Conn.Close(); err != nil && !errors.Is(err, giznet.ErrConnClosed) {
				closeErr = errors.Join(closeErr, err)
			}
		}
		h.stopInputAccessRefresh()
		if h.agentInput != nil {
			closeErr = errors.Join(closeErr, h.agentInput.Close())
		}
		if h.agentHost != nil {
			timeout := h.runtimeStopTimeout
			if timeout <= 0 {
				timeout = peerConnRuntimeStopTimeout
			}
			ctx, cancel := context.WithTimeout(h.logContext(), timeout)
			defer cancel()
			_, err := h.agentHost.Shutdown(ctx)
			closeErr = errors.Join(closeErr, err)
		}
		mx := h.mixer
		if mx != nil {
			closeErr = errors.Join(closeErr, mx.Close())
		}
	})
	return closeErr
}

func (h *PeerConn) retire() {
	if h == nil {
		return
	}
	if h.Conn != nil && h.Service != nil && h.Service.manager != nil {
		h.Service.manager.retirePeer(h.Conn.PublicKey(), h.Conn, func() {
			if h.retiring.CompareAndSwap(false, true) {
				h.registration.Store(nil)
			}
		})
		return
	}
	if h.retiring.CompareAndSwap(false, true) {
		h.registration.Store(nil)
	}
}

func (h *PeerConn) beginRetiring() func() {
	previousRetiring := h.retiring.Swap(true)
	previousRegistration := h.registration.Swap(nil)
	return func() {
		h.registration.Store(previousRegistration)
		h.retiring.Store(previousRetiring)
	}
}

func (h *PeerConn) isRetiring() bool {
	return h != nil && h.retiring.Load()
}

func (h *PeerConn) handleEventStream(stream net.Conn) error {
	if stream == nil {
		return nil
	}
	unsubscribe, err := h.events.Subscribe(stream)
	if err != nil {
		return err
	}
	defer unsubscribe()
	defer func() { _ = stream.Close() }()
	return h.readEventStream(stream)
}

func (h *PeerConn) readEventStream(stream net.Conn) (err error) {
	if stream == nil {
		return nil
	}
	h.startInputAccessRefresh()
	defer h.stopInputAccessRefresh()
	var terminalErr error
	defer func() {
		if terminalErr == nil {
			terminalErr = err
		}
		h.streamLifecycle.finish("peer_input", terminalErr)
	}()
	for {
		event, err := readPeerStreamEvent(stream)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				terminalErr = err
				return nil
			}
			return err
		}
		if h.isRetiring() {
			// Keep the mandatory Event transport alive for the delete RPC's
			// acknowledgement. Its terminal callback owns association close.
			continue
		}
		if err := h.flushAudioInputBoundary(h.logContext(), event); err != nil {
			return err
		}
		authorized, err := h.authorizeInputEvent(h.logContext(), event)
		if err != nil {
			if h.isRetiring() {
				continue
			}
			return err
		}
		if !authorized {
			continue
		}
		h.streamLifecycle.observeInput(event)
		chunk, err := peerStreamEventToChunk(event)
		if err != nil {
			return err
		}
		if raw, ok := h.Conn.(giznet.RTPAudioReader); ok && raw.RTPAudio() && opusmedia.OutputMode(h.audioInputMode.Load()) == opusmedia.OutputPCM {
			if blob, ok := chunk.Part.(*genx.Blob); ok && isOpusBlob(blob) && len(blob.Data) == 0 {
				chunk.Part = &genx.Blob{MIMEType: "audio/pcm;rate=16000;channels=1", OriginalAudio: blob}
			}
		}
		if err := h.pushAgentInputChunk(h.logContext(), chunk); err != nil {
			if h.isRetiring() || errors.Is(err, ErrPeerConnRetiring) {
				continue
			}
			return err
		}
		if event.Type == eventpb.PeerEventType_PEER_EVENT_TYPE_BOS &&
			event.StreamKindValue() == eventpb.StreamKind_STREAM_KIND_AUDIO {
			h.updateAcceptedAudioRevision(event.StreamID())
			// A successful event write does not order the independent Opus
			// packet channel. Acknowledge only after authorization and routing.
			if err := h.events.Broadcast(&eventpb.PeerEvent{
				Version: eventpb.Version,
				Type:    eventpb.PeerEventType_PEER_EVENT_TYPE_AUDIO_INPUT_READY,
				Payload: &eventpb.PeerEvent_AudioInputReady{AudioInputReady: &eventpb.AudioInputReady{StreamId: event.StreamID()}},
			}); err != nil {
				return err
			}
		}
	}
}

// flushAudioInputBoundary runs outside authorization and input state locks.
// The packet pump dispatches the current epoch before EOS revokes its route.
func (h *PeerConn) flushAudioInputBoundary(ctx context.Context, event *eventpb.PeerEvent) error {
	if event == nil {
		return nil
	}
	boundary := event.Type == eventpb.PeerEventType_PEER_EVENT_TYPE_BOS && event.StreamKindValue() == eventpb.StreamKind_STREAM_KIND_AUDIO
	if event.Type == eventpb.PeerEventType_PEER_EVENT_TYPE_EOS {
		h.inputAccessMu.Lock()
		boundary = h.acceptedAudioInput && (event.StreamID() == "" || event.StreamID() == h.acceptedAudioStream)
		h.inputAccessMu.Unlock()
	}
	reader := h.mediaReader.Load()
	if !boundary || reader == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, peerConnInputAbortTimeout)
	defer cancel()
	var err error
	if event.Type == eventpb.PeerEventType_PEER_EVENT_TYPE_BOS {
		err = reader.Discard(ctx)
	} else {
		err = reader.Flush(ctx)
	}
	if errors.Is(err, io.ErrClosedPipe) {
		return nil
	}
	return err
}

func (h *PeerConn) rejectDuplicateEventStreams(listener giznet.ServiceListener) error {
	for {
		stream, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || isPeerServiceClosed(err) {
				return nil
			}
			return err
		}
		_ = stream.Close()
	}
}

// authorizeInputEvent gates BOS/EOS and text turns on the Peer's current run
// Workspace. Workflow Workspaces admit input as before. SFU Workspaces admit
// input only while the Peer is a current member of the bound Social resource,
// the Workspace has not been revoked on this connection, and the SFU runtime
// is active. Decisions are cached per runtime revision and refreshed in the
// background; expiration and refresh failures deny input locally.
func (h *PeerConn) authorizeInputEvent(ctx context.Context, event *eventpb.PeerEvent) (bool, error) {
	if h == nil || event == nil || h.Service == nil || h.Service.manager == nil || h.Conn == nil {
		return true, nil
	}
	switch event.Type {
	case eventpb.PeerEventType_PEER_EVENT_TYPE_BOS,
		eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
		eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DELTA,
		eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DONE:
	default:
		return true, nil
	}
	streamID := event.StreamID()
	if h.inputStreamDenied(streamID) {
		if event.Type == eventpb.PeerEventType_PEER_EVENT_TYPE_EOS ||
			event.Type == eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DONE {
			h.clearDeniedInputStream(streamID, event.StreamKindValue())
		}
		return false, nil
	}
	permission := h.inputPermission(ctx, false)
	if permission.denial != nil {
		return h.rejectInputEvent(ctx, event, streamID, permission.denial)
	}
	if denial := h.audioInputModeDenial(ctx, event, permission.run.workspaceName, permission.isSFU); denial != nil {
		return h.rejectInputEvent(ctx, event, streamID, denial)
	}
	if allowed, err := h.prepareAudioInputMode(ctx, event, permission.isSFU); err != nil || !allowed {
		return allowed, err
	}
	h.acceptInputEvent(event, streamID, permission.run.workspaceName, permission.isSFU, permission.revision)
	return true, nil
}

// prepareAudioInputMode selects the media format before accepting a new route.
// The packet pump owns decoder and reorder changes; no input lock spans its fence.
func (h *PeerConn) prepareAudioInputMode(ctx context.Context, event *eventpb.PeerEvent, isSFU bool) (bool, error) {
	if event.Type != eventpb.PeerEventType_PEER_EVENT_TYPE_BOS || event.StreamKindValue() != eventpb.StreamKind_STREAM_KIND_AUDIO {
		return true, nil
	}
	raw, timed := h.Conn.(giznet.RTPAudioReader)
	if !timed || !raw.RTPAudio() {
		return true, nil
	}
	if !isSFU && !opus.IsRuntimeSupported() {
		return h.rejectInputEvent(ctx, event, event.StreamID(), &inputAccessError{
			Code: "AUDIO_DECODER_UNAVAILABLE", Message: "PCM audio input requires a native Opus decoder",
		})
	}
	mode := opusmedia.OutputPCM
	if isSFU {
		mode = opusmedia.OutputEncoded
	}
	// A replacement BOS supersedes the previous admission before changing mode.
	// The new route is admitted only after the packet owner acknowledges it.
	h.inputAccessMu.Lock()
	h.acceptedAudioInput = false
	h.inputAccessMu.Unlock()
	h.mediaReaderMu.Lock()
	h.audioInputMode.Store(uint32(mode))
	reader := h.mediaReader.Load()
	h.mediaReaderMu.Unlock()
	if reader == nil {
		return true, nil // The packet pump will install the selected initial mode.
	}
	ctx, cancel := context.WithTimeout(ctx, peerConnInputAbortTimeout)
	defer cancel()
	if err := reader.SetOutputMode(ctx, mode); err != nil {
		return false, err
	}
	return true, nil
}

// audioInputModeDenial checks an explicitly declared audio mode against the
// selected Doubao realtime Workspace. Older clients omit input_mode and retain
// their existing wire behavior; the server cannot infer their intended mode.
func (h *PeerConn) audioInputModeDenial(ctx context.Context, event *eventpb.PeerEvent, workspaceName string, isSFU bool) *inputAccessError {
	if event.Type != eventpb.PeerEventType_PEER_EVENT_TYPE_BOS ||
		event.StreamKindValue() != eventpb.StreamKind_STREAM_KIND_AUDIO || isSFU {
		return nil
	}
	declared := event.GetBos().GetInputMode()
	if declared == eventpb.AudioInputMode_AUDIO_INPUT_MODE_UNSPECIFIED {
		return nil
	}
	if declared != eventpb.AudioInputMode_AUDIO_INPUT_MODE_PUSH_TO_TALK &&
		declared != eventpb.AudioInputMode_AUDIO_INPUT_MODE_REALTIME {
		return &inputAccessError{Code: "INVALID_AUDIO_INPUT_MODE", Message: "audio input mode must be push-to-talk or realtime"}
	}
	manager := h.Service.manager
	if manager.Workspaces == nil || manager.Workflows == nil {
		return &inputAccessError{Code: "INPUT_MODE_CHECK_FAILED", Message: "workspace input mode could not be checked", Retryable: true}
	}
	resources := &peerresource.Server{Caller: h.Conn.PublicKey(), Workspaces: manager.Workspaces}
	workspace, err := resources.ResolveWorkspaceForAccessCheck(ctx, workspaceName)
	if err != nil {
		return &inputAccessError{Code: "INPUT_MODE_CHECK_FAILED", Message: "workspace input mode could not be checked", Retryable: true}
	}
	response, err := manager.Workflows.GetWorkflow(ctx, adminhttp.GetWorkflowRequestObject{Id: workspace.WorkflowId})
	if err != nil {
		return &inputAccessError{Code: "INPUT_MODE_CHECK_FAILED", Message: "workspace input mode could not be checked", Retryable: true}
	}
	workflow, ok := response.(adminhttp.GetWorkflow200JSONResponse)
	if !ok {
		return &inputAccessError{Code: "INPUT_MODE_CHECK_FAILED", Message: "workspace input mode could not be checked", Retryable: true}
	}
	if apitypes.Workflow(workflow).Spec.DoubaoRealtime == nil {
		return nil
	}
	want := eventpb.AudioInputMode_AUDIO_INPUT_MODE_PUSH_TO_TALK
	if workspace.Parameters != nil {
		parameters, err := workspace.Parameters.AsDoubaoRealtimeWorkspaceParameters()
		if err != nil {
			return &inputAccessError{Code: "INPUT_MODE_CHECK_FAILED", Message: "workspace input mode could not be checked", Retryable: true}
		}
		if parameters.Input != nil && *parameters.Input == apitypes.WorkspaceInputModeRealtime {
			want = eventpb.AudioInputMode_AUDIO_INPUT_MODE_REALTIME
		}
	}
	// A realtime Workspace also handles an explicit push-to-talk turn: its
	// provider can detect the end of speech, and the client may close input.
	// A push-to-talk Workspace requires EOS, which realtime input never sends.
	if declared == want || (want == eventpb.AudioInputMode_AUDIO_INPUT_MODE_REALTIME && declared == eventpb.AudioInputMode_AUDIO_INPUT_MODE_PUSH_TO_TALK) {
		return nil
	}
	return &inputAccessError{
		Code:    "WORKSPACE_INPUT_MODE_MISMATCH",
		Message: "realtime audio input requires a REALTIME Workspace; the selected Doubao Workspace uses push-to-talk. Set doubao_realtime_workspace_parameters.input=WORKSPACE_INPUT_MODE_REALTIME",
	}
}

func (h *PeerConn) rejectInputEvent(
	ctx context.Context,
	event *eventpb.PeerEvent,
	streamID string,
	denial *inputAccessError,
) (bool, error) {
	abortCurrentTurn := h.markDeniedInputStream(streamID, event.StreamKindValue())
	terminal := event.Type == eventpb.PeerEventType_PEER_EVENT_TYPE_EOS ||
		event.Type == eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DONE
	if terminal {
		h.clearDeniedInputStream(streamID, event.StreamKindValue())
	}
	var abortErr error
	if abortCurrentTurn {
		abortErr = h.abortAgentInputTurn(ctx)
	}
	broadcastErr := h.events.Broadcast(&eventpb.PeerEvent{
		Version: eventpb.Version,
		Type:    eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
		Payload: &eventpb.PeerEvent_Eos{Eos: &eventpb.StreamEnd{
			StreamId: streamID,
			Kind:     event.StreamKindValue(),
			Label:    "assistant",
			Error:    inputAccessEventError(denial),
		}},
	})
	if err := errors.Join(abortErr, broadcastErr); err != nil {
		return false, err
	}
	return false, nil
}

// abortAgentInputTurn interrupts the Agent turn fed by a denied input stream
// without closing the runtime input source. A control-only BOS with a fresh
// StreamID supersedes denied audio still buffered in the realtime source, makes
// Audio Dock interrupt the open assistant routes, and resets the text Agent's
// pending input. Closing the source instead ended the whole Agent pipeline with
// a clean EOF, which the runtime then reported as an unexpected output end.
//
// The push runs under a bounded child of ctx because an input source may wait
// for queue capacity while this call holds agentInputMu. Without that bound a
// flooding peer, or a runtime that stopped consuming input, would block peer
// teardown and every later input transition behind the same lock.
func (h *PeerConn) abortAgentInputTurn(ctx context.Context) error {
	if h == nil || h.agentInput == nil {
		return nil
	}
	if ctx == nil {
		ctx = h.logContext()
	}
	ctx, cancel := context.WithTimeout(ctx, peerConnInputAbortTimeout)
	defer cancel()
	h.agentInputMu.Lock()
	defer h.agentInputMu.Unlock()
	err := h.agentInput.Push(ctx, agentInputInterruptChunk())
	if errors.Is(err, agenthost.ErrNoActiveInput) {
		return nil
	}
	if err == nil {
		h.streamLifecycle.observeInterrupt()
	}
	return err
}

// agentInputInterruptChunk is the control-only BOS that aborts the in-flight
// input turn. It carries no MIME type so Audio Dock treats it as a text-turn
// boundary rather than audio, and its fresh StreamID matches no device stream.
func agentInputInterruptChunk() *genx.MessageChunk {
	return &genx.MessageChunk{
		Role: genx.RoleUser,
		Ctrl: &genx.StreamCtrl{StreamID: genx.NewStreamID(), BeginOfStream: true},
	}
}

// peerRunState is the input-facing view of the Peer's run selection: the
// Workspace input belongs to, and whether its runtime is already active.
type peerRunState struct {
	workspaceName string
	active        bool
}

func (h *PeerConn) currentRunState(ctx context.Context) (peerRunState, error) {
	if h == nil || h.Service == nil || h.Service.manager == nil || h.Service.manager.PeerRun == nil || h.Conn == nil {
		return peerRunState{}, errors.New("gizclaw: Peer run state is unavailable")
	}
	run, err := h.Service.manager.PeerRun.GetRunAgent(ctx, h.Conn.PublicKey())
	if err != nil {
		return peerRunState{}, err
	}
	if run.Active != nil {
		return peerRunState{workspaceName: strings.TrimSpace(run.Active.WorkspaceName), active: true}, nil
	}
	if run.Pending != nil {
		return peerRunState{workspaceName: strings.TrimSpace(run.Pending.WorkspaceName)}, nil
	}
	return peerRunState{}, nil
}

func (h *PeerConn) currentInputWorkspace(ctx context.Context) (string, error) {
	if h == nil {
		return "", ErrNilPeerConn
	}
	if h.agentHost != nil {
		status, err := h.agentHost.Status(ctx)
		if err != nil {
			return "", err
		}
		if status.WorkspaceName != nil {
			return *status.WorkspaceName, nil
		}
	}
	h.permissions.mu.Lock()
	defer h.permissions.mu.Unlock()
	if h.permissions.valid {
		return h.permissions.value.run.workspaceName, nil
	}
	return "", nil
}

func (h *PeerConn) inputStreamDenied(streamID string) bool {
	h.inputAccessMu.Lock()
	defer h.inputAccessMu.Unlock()
	if streamID == "audio" && h.deniedAudioInput {
		return true
	}
	_, denied := h.deniedInputStreams[streamID]
	return denied
}

func (h *PeerConn) markDeniedInputStream(streamID string, kind eventpb.StreamKind) bool {
	h.inputAccessMu.Lock()
	defer h.inputAccessMu.Unlock()
	_, accepted := h.acceptedInputStreams[streamID]
	delete(h.acceptedInputStreams, streamID)
	if h.deniedInputStreams == nil {
		h.deniedInputStreams = make(map[string]struct{})
	}
	if len(h.deniedInputStreams) >= maxDeniedInputStreams {
		clear(h.deniedInputStreams)
	}
	h.deniedInputStreams[streamID] = struct{}{}
	if kind == eventpb.StreamKind_STREAM_KIND_AUDIO {
		h.deniedAudioInput = true
		h.deniedAudioStream = streamID
		h.deniedAudioSFU = h.acceptedAudioSFU && h.acceptedAudioStream == streamID
		h.acceptedAudioInput = false
		h.acceptedAudioStream = ""
		h.acceptedAudioSFU = false
		h.acceptedAudioWorkspace = ""
	}
	return accepted
}

func (h *PeerConn) clearDeniedInputStream(streamID string, kind eventpb.StreamKind) {
	h.inputAccessMu.Lock()
	defer h.inputAccessMu.Unlock()
	delete(h.deniedInputStreams, streamID)
	if kind == eventpb.StreamKind_STREAM_KIND_AUDIO || streamID == h.deniedAudioStream {
		h.deniedAudioInput = false
		h.deniedAudioStream = ""
		h.deniedAudioSFU = false
	}
}

func (h *PeerConn) acceptInputEvent(
	event *eventpb.PeerEvent,
	streamID string,
	workspaceName string,
	isSFU bool,
	revision uint64,
) {
	if event == nil {
		return
	}
	h.inputAccessMu.Lock()
	defer h.inputAccessMu.Unlock()
	if h.acceptedInputStreams == nil {
		h.acceptedInputStreams = make(map[string]eventpb.StreamKind)
	}
	kind := event.StreamKindValue()
	switch event.Type {
	case eventpb.PeerEventType_PEER_EVENT_TYPE_BOS:
		if len(h.acceptedInputStreams) >= maxDeniedInputStreams {
			clear(h.acceptedInputStreams)
		}
		h.acceptedInputStreams[streamID] = kind
		if kind == eventpb.StreamKind_STREAM_KIND_AUDIO {
			h.deniedAudioInput = false
			h.deniedAudioStream = ""
			h.acceptedAudioInput = true
			h.acceptedAudioStream = streamID
			h.acceptedAudioSFU = isSFU
			h.acceptedAudioWorkspace = strings.TrimSpace(workspaceName)
			h.acceptedAudioRevision = revision
		}
	case eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DELTA:
		if len(h.acceptedInputStreams) >= maxDeniedInputStreams {
			clear(h.acceptedInputStreams)
		}
		h.acceptedInputStreams[streamID] = kind
	case eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
		eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DONE:
		delete(h.acceptedInputStreams, streamID)
		if streamID == "" || streamID == h.acceptedAudioStream {
			h.acceptedAudioInput = false
			h.acceptedAudioStream = ""
			h.acceptedAudioSFU = false
			h.acceptedAudioWorkspace = ""
		}
	}
}

func (h *PeerConn) audioInputAccepted() bool {
	h.inputAccessMu.Lock()
	defer h.inputAccessMu.Unlock()
	return h.acceptedAudioInput && !h.deniedAudioInput
}

// authorizeAudioPacket uses only the accepted stream and local AgentHost
// revision. Selection, reload, and stop invalidate older audio streams without
// a database lookup for each Opus packet. SFU session refresh governs revocation.
func (h *PeerConn) authorizeAudioPacket(_ context.Context) (bool, error) {
	if h == nil {
		return false, nil
	}
	h.inputAccessMu.Lock()
	accepted := h.acceptedAudioInput && !h.deniedAudioInput
	countDrop := !accepted && h.deniedAudioInput && h.deniedAudioSFU
	streamID := h.acceptedAudioStream
	revision := h.acceptedAudioRevision
	h.inputAccessMu.Unlock()
	if !accepted {
		if countDrop {
			h.sfuDroppedPackets.Add(1)
		}
		return false, nil
	}
	if !h.permissionAllowsAudio(revision) {
		return false, nil
	}
	current := h.agentHost.RuntimeRevision()
	if current == revision && current%2 == 0 {
		return true, nil
	}
	h.inputAccessMu.Lock()
	if h.acceptedAudioInput &&
		h.acceptedAudioStream == streamID &&
		h.acceptedAudioRevision == revision {
		delete(h.acceptedInputStreams, streamID)
		h.acceptedAudioInput = false
		h.acceptedAudioStream = ""
		h.acceptedAudioSFU = false
		h.acceptedAudioWorkspace = ""
	}
	h.inputAccessMu.Unlock()
	return false, nil
}

// updateAcceptedAudioRevision accounts for a same-workspace runtime recovery
// performed while accepting BOS. A concurrent switch cannot revive the stream.
func (h *PeerConn) updateAcceptedAudioRevision(streamID string) {
	if h.agentHost == nil {
		return
	}
	revision := h.agentHost.RuntimeRevision()
	if revision%2 != 0 {
		return
	}
	status, err := h.agentHost.Status(h.logContext())
	if err != nil || status.WorkspaceName == nil || status.State != apitypes.PeerRunStatusStateRunning {
		return
	}
	h.inputAccessMu.Lock()
	previous := h.acceptedAudioRevision
	updated := h.agentHost.RuntimeRevision() == revision && h.acceptedAudioInput && h.acceptedAudioStream == streamID && h.acceptedAudioWorkspace == *status.WorkspaceName
	if updated {
		h.acceptedAudioRevision = revision
	}
	h.inputAccessMu.Unlock()
	if updated {
		h.advanceInputPermissionRevision(*status.WorkspaceName, previous, revision)
	}
}

// pushAuthorizedAudioChunk keeps the authorization revision through delivery.
// If a switch wins the transition gate, the packet is discarded.
func (h *PeerConn) pushAuthorizedAudioChunk(ctx context.Context, chunk *genx.MessageChunk) error {
	h.inputAccessMu.Lock()
	accepted := h.acceptedAudioInput && !h.deniedAudioInput
	revision := h.acceptedAudioRevision
	h.inputAccessMu.Unlock()
	if !accepted {
		return nil
	}
	if h.agentHost == nil {
		return h.pushAgentInputChunk(ctx, chunk)
	}
	_, err := h.agentHost.PushInputIfCurrentRevision(ctx, revision, peerConnInputPusher{peer: h, input: h.agentInput}, chunk)
	if errors.Is(err, agenthost.ErrNoActiveInput) {
		return nil
	}
	return err
}

func (h *PeerConn) broadcastAgentOutputError(_ context.Context, _ string, err error) {
	if h == nil || h.events == nil || err == nil {
		return
	}
	errorEvent := &eventpb.EventError{Code: "AGENT_OUTPUT_ERROR", Message: err.Error(), Retryable: true}
	if code, message, retryable, ok := genx.PublicErrorDetails(err); ok {
		errorEvent.Code, errorEvent.Message, errorEvent.Retryable = code, message, retryable
	}
	_ = h.events.Broadcast(&eventpb.PeerEvent{
		Version: eventpb.Version,
		Type:    eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
		Payload: &eventpb.PeerEvent_Eos{Eos: &eventpb.StreamEnd{
			StreamId: "agent-output-error",
			Label:    "agent",
			Error:    errorEvent,
		}},
	})
}

// admitAudioPackets rejects unauthorized media before native decoding or
// reordering. The raw read and local authorization run without a state lock held.
// Final authorization and revision-gated delivery still own Agent input access.
func (h *PeerConn) admitAudioPackets(raw opusmedia.RawReader) opusmedia.RawReader {
	return func(ctx context.Context, buf []byte) (byte, int, *packet.OpusInfo, error) {
		for {
			if err := ctx.Err(); err != nil {
				return 0, 0, nil, err
			}
			protocol, n, info, err := raw(ctx, buf)
			if err != nil || protocol != giznet.ProtocolOpusPacket {
				return protocol, n, info, err
			}
			if h.isRetiring() {
				continue
			}
			authorized, err := h.authorizeAudioPacket(ctx)
			if err != nil {
				return 0, 0, nil, err
			}
			if authorized {
				return protocol, n, info, nil
			}
		}
	}
}

func (h *PeerConn) serveDirectPackets() error {
	buf := make([]byte, 64*1024)
	ctx, cancel := context.WithCancel(h.logContext())
	defer cancel()
	var peer giznet.PublicKey
	if h != nil && h.Conn != nil {
		peer = h.Conn.PublicKey()
	}
	var manager *Manager
	if h != nil && h.Service != nil {
		manager = h.Service.manager
	}
	if manager != nil && !peer.IsZero() {
		h.telemetryStatusMu = manager.retainTelemetryStatusLock(peer, true)
		defer func() {
			h.telemetryStatusMu = nil
			manager.releaseTelemetryStatusLock(peer)
		}()
	}
	telemetryPackets := make(chan []byte, peerConnTelemetryQueueSize)
	telemetryDone := make(chan struct{})
	go h.processTelemetryPackets(ctx, telemetryPackets, telemetryDone)
	defer func() {
		close(telemetryPackets)
		select {
		case <-telemetryDone:
		case <-time.After(peerConnTelemetryShutdownTimeout):
			cancel()
		}
	}()
	var media *opusmedia.PacketReader
	if raw, ok := h.Conn.(giznet.RTPAudioReader); ok && raw.RTPAudio() {
		// Coordinate the initial mode with a BOS that arrived before this pump.
		// Construction validates local config only; it starts no native work.
		h.mediaReaderMu.Lock()
		var err error
		media, err = opusmedia.NewPacketReader(h.admitAudioPackets(raw.ReadPacket), opusmedia.Config{OutputMode: opusmedia.OutputMode(h.audioInputMode.Load())})
		if err == nil {
			h.mediaReader.Store(media)
		}
		h.mediaReaderMu.Unlock()
		if err != nil {
			return err
		}
		defer func() {
			h.mediaReader.Store(nil)
			_ = media.Close()
		}()
	}
	for {
		var protocol byte
		var n int
		var audio *opusmedia.Frame
		var err error
		if media != nil {
			protocol, n, audio, err = media.Read(ctx, buf)
		} else {
			protocol, n, err = h.Conn.Read(buf)
		}
		if err != nil {
			// A final receiver flush can join decoder startup failure with a
			// normal transport close. The codec failure must reach the owner.
			if errors.Is(err, codecconv.ErrOpusDecoderInit) {
				return err
			}
			if errors.Is(err, io.EOF) ||
				errors.Is(err, net.ErrClosed) ||
				errors.Is(err, giznet.ErrConnClosed) ||
				errors.Is(err, giznet.ErrClosed) ||
				errors.Is(err, giznet.ErrServiceMuxClosed) {
				return nil
			}
			return err
		}
		if h.isRetiring() {
			continue
		}
		switch protocol {
		case giznet.ProtocolOpusPacket:
			var chunk *genx.MessageChunk
			if audio != nil {
				var blob *genx.Blob
				if media.OutputMode() == opusmedia.OutputEncoded {
					if len(audio.Original) == 0 {
						continue
					}
					blob = &genx.Blob{MIMEType: "audio/opus", Data: audio.Original, AudioTiming: packet.NewOpusTiming(audio.Info)}
				} else {
					if len(audio.PCM) == 0 {
						continue
					}
					blob = &genx.Blob{MIMEType: "audio/pcm;rate=16000;channels=1", Data: audio.PCM, ConcealedAudio: audio.Concealed}
					if len(audio.Original) > 0 {
						blob.OriginalAudio = &genx.Blob{MIMEType: "audio/opus", Data: audio.Original}
					}
				}
				chunk = &genx.MessageChunk{Part: blob, Ctrl: &genx.StreamCtrl{StreamID: "audio"}}
			} else {
				var ok bool
				chunk, ok = opusPacketChunk(buf[:n])
				if !ok {
					continue
				}
			}
			authorized, err := h.authorizeAudioPacket(h.logContext())
			if err != nil {
				return err
			}
			if !authorized {
				continue
			}
			if err := h.pushAuthorizedAudioChunk(h.logContext(), chunk); err != nil {
				if h.isRetiring() || errors.Is(err, ErrPeerConnRetiring) {
					continue
				}
				return err
			}
		case EventStreamTelemetry:
			payload := append([]byte(nil), buf[:n]...)
			select {
			case telemetryPackets <- payload:
			default:
				slog.WarnContext(ctx, "gizclaw: peer telemetry packet dropped", "reason", "queue_full")
			}
		default:
			// Unknown direct packets are ignored by the echo slice; service
			// protocols continue to be handled by service streams.
		}
	}
}

func (h *PeerConn) processTelemetryPackets(ctx context.Context, packets <-chan []byte, done chan<- struct{}) {
	defer close(done)
	for payload := range packets {
		if h.isRetiring() {
			continue
		}
		if err := h.handleTelemetryPacket(ctx, payload); err != nil && !errors.Is(err, context.Canceled) {
			slog.WarnContext(ctx, "gizclaw: peer telemetry packet ignored", "error", err)
		}
	}
}

func (h *PeerConn) handleTelemetryPacket(ctx context.Context, payload []byte) error {
	if h == nil || h.Conn == nil || h.Service == nil || h.Service.manager == nil {
		return ErrNilPeerConnService
	}
	manager := h.Service.manager
	peer := h.Conn.PublicKey()
	service := &peertelemetry.Service{
		Metrics: manager.Metrics,
		Status: peerConnTelemetryStatusSync{
			mu:   h.telemetryStatusLock(peer),
			next: peertelemetry.StatusSync{Store: manager.PeerRun},
		},
	}
	return service.ReportPacket(ctx, peer, payload)
}

func (h *PeerConn) telemetryStatusLock(peer giznet.PublicKey) *sync.Mutex {
	if h != nil && h.telemetryStatusMu != nil {
		return h.telemetryStatusMu
	}
	if h == nil || h.Service == nil || h.Service.manager == nil {
		return nil
	}
	return h.Service.manager.telemetryStatusLock(peer)
}

type peerConnTelemetryStatusSync struct {
	mu   *sync.Mutex
	next peertelemetry.StatusService
}

func (s peerConnTelemetryStatusSync) SyncTelemetryStatus(ctx context.Context, peer giznet.PublicKey, patch peertelemetry.StatusPatch) error {
	if s.next == nil {
		return peertelemetry.ErrStatusServiceNil
	}
	if s.mu == nil {
		return s.next.SyncTelemetryStatus(ctx, peer, patch)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.next.SyncTelemetryStatus(ctx, peer, patch)
}

func (h *PeerConn) pushAgentInputChunk(ctx context.Context, chunk *genx.MessageChunk) error {
	if h == nil || chunk == nil {
		return nil
	}
	if h.isRetiring() {
		return ErrPeerConnRetiring
	}
	host := h.agentHost
	input := h.agentInput
	if input == nil {
		if chunk.IsBeginOfStream() {
			return agenthost.ErrNoActiveInput
		}
		return nil
	}
	if host == nil {
		return peerConnInputPusher{peer: h, input: input}.Push(ctx, chunk)
	}
	inputPusher := peerConnInputPusher{peer: h, input: input}
	revision, pushed, err := host.PushInput(ctx, inputPusher, chunk)
	if !pushed {
		if err == nil && chunk.IsBeginOfStream() {
			return agenthost.ErrNoActiveInput
		}
		return err
	}
	if !errors.Is(err, agenthost.ErrNoActiveInput) {
		return err
	}
	reloaded, err := host.ReloadAndPushInputIfCurrentRevision(ctx, revision, inputPusher, chunk)
	if !reloaded {
		if err == nil && chunk.IsBeginOfStream() {
			return agenthost.ErrNoActiveInput
		}
		return err
	}
	if errors.Is(err, agenthost.ErrNoActiveInput) && !chunk.IsBeginOfStream() {
		return nil
	}
	return err
}

func (h *PeerConn) streamMixedAudioLoop() {
	hasWrittenBefore := false
	for !h.isClosed() && !h.isRetiring() {
		wrote, err := h.streamMixedAudio(hasWrittenBefore)
		hasWrittenBefore = hasWrittenBefore || wrote
		if err == nil {
			continue
		}
		if h.isExpectedMixedAudioClose(err) {
			slog.DebugContext(h.logContext(), "gizclaw: mixed audio stream ended", "error", err)
			return
		}
		slog.ErrorContext(h.logContext(), "gizclaw: mixed audio stream failed; retrying", "error", err)
	}
}

func (h *PeerConn) isExpectedMixedAudioClose(err error) bool {
	return h.isClosed() ||
		h.isRetiring() ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, context.Canceled) ||
		isPeerServiceClosed(err)
}

// newPeerConnOpusEncoder creates the downlink encoder with the complexity the
// mixed peer stream is sent at.
func newPeerConnOpusEncoder() (*opus.Encoder, error) {
	enc, err := opus.NewEncoder(peerConnMixerFormat.SampleRate(), peerConnMixerFormat.Channels(), opus.ApplicationAudio)
	if err != nil {
		return nil, err
	}
	if err := enc.SetComplexity(peerConnOpusComplexity); err != nil {
		_ = enc.Close()
		return nil, err
	}
	return enc, nil
}

func (h *PeerConn) streamMixedAudio(hasWrittenBefore bool) (wrote bool, err error) {
	mx := h.mixer
	enc, err := newPeerConnOpusEncoder()
	if err != nil {
		return false, err
	}
	defer func() {
		_ = enc.Close()
	}()
	waitForPacing, stopPacing := h.audioPacingWaiter()
	defer stopPacing()

	frameSize := int(peerConnMixerFormat.SamplesInDuration(peerConnOpusFrameDuration))
	for {
		if h.isRetiring() {
			return wrote, nil
		}
		chunk, err := peerConnMixerFormat.ReadChunk(mx, peerConnOpusFrameDuration)
		if err != nil {
			if h.isClosed() && errors.Is(err, io.ErrClosedPipe) {
				return wrote, nil
			}
			return wrote, err
		}

		packet, err := enc.Encode(peerConnPCMChunkToInt16(chunk), frameSize)
		if err != nil {
			return wrote, err
		}
		if !waitForPacing() {
			return wrote, nil
		}
		if !hasWrittenBefore {
			hasWrittenBefore = true
			wrote = true
		}
		if err := h.writeOpusPacket(packet); err != nil {
			return wrote, err
		}
	}
}

// writeOpusPacket writes one Opus packet to the device track. The mixer
// egress and passthrough routes share the track, and the underlying
// packetizer is not safe for concurrent writers, so every write is
// serialized here. The mixer only writes while it owns at least one track
// (pcm.Mixer.Read blocks otherwise), so an SFU passthrough route, which
// creates no mixer track, is never interleaved with mixer silence.
func (h *PeerConn) writeOpusPacket(packet []byte) error {
	if h == nil || h.Conn == nil {
		return ErrNilPeerConnTransport
	}
	h.opusWriteMu.Lock()
	defer h.opusWriteMu.Unlock()
	_, err := h.Conn.Write(giznet.ProtocolOpusPacket, packet)
	return err
}

// writeLocalOpusPacket delegates selected SFU audio to the transport's shared
// local media clock. Transparent Edge packet forwarding uses WritePacket instead.
func (h *PeerConn) writeLocalOpusPacket(ctx context.Context, payload []byte, timing *packet.OpusTiming, segment string) error {
	if h == nil || h.Conn == nil {
		return ErrNilPeerConnTransport
	}
	h.opusWriteMu.Lock()
	defer h.opusWriteMu.Unlock()
	if writer, ok := h.Conn.(giznet.LocalAudioWriter); ok {
		_, err := writer.WriteLocalAudio(ctx, payload, timing, segment)
		return err
	}
	if timing != nil {
		return errors.New("gizclaw: transport cannot preserve local audio timing")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := h.Conn.Write(giznet.ProtocolOpusPacket, payload)
	return err
}

// peerConnAudioPacer keeps the device roughly peerConnPacingBufferTarget of
// audio ahead of its playback clock. surplus is the lead built into the absolute
// schedule, not a measurement of the receiver's buffer. An overdue deadline is
// retained so late timers and writes do not permanently shift the audio timeline.
type peerConnAudioPacer struct {
	next    time.Time
	surplus time.Duration
}

func (p *peerConnAudioPacer) waitDuration(now time.Time, idle time.Duration) time.Duration {
	if idle > peerConnPacingBufferTarget {
		// No tracks existed long enough to drain the target buffer. Start a
		// new timeline instead of recovering silence between replies.
		*p = peerConnAudioPacer{}
	}
	if p.next.IsZero() {
		p.next = now
		return 0
	}
	period := peerConnPacingSteadyPeriod
	if deficit := peerConnPacingBufferTarget - p.surplus; deficit > 0 {
		period -= min(deficit, peerConnPacingMaxRecoveryPerPkt)
	}
	// Build the target lead gradually, then advance on the media clock even
	// when processing or timer wakeups are late.
	p.surplus += peerConnOpusFrameDuration - period
	p.next = p.next.Add(period)
	return max(0, p.next.Sub(now))
}

func (h *PeerConn) audioPacingWaiter() (func() bool, func()) {
	if h != nil && h.audioPacing != nil {
		return func() bool {
			_, ok := <-h.audioPacing
			return ok
		}, func() {}
	}
	timer := time.NewTimer(peerConnPacingMinimumPeriod)
	if !timer.Stop() {
		<-timer.C
	}
	pacer := peerConnAudioPacer{}
	var previousIdle time.Duration
	if h != nil && h.mixer != nil {
		previousIdle = h.mixer.IdleDuration()
	}
	return func() bool {
		var idle time.Duration
		if h != nil && h.mixer != nil {
			totalIdle := h.mixer.IdleDuration()
			idle = totalIdle - previousIdle
			previousIdle = totalIdle
		}
		delay := pacer.waitDuration(time.Now(), idle)
		if delay > 0 {
			timer.Reset(delay)
			<-timer.C
		}
		return true
	}, func() { timer.Stop() }
}

func (h *PeerConn) isClosed() bool {
	if h == nil {
		return true
	}
	return h.closed.Load()
}

func peerConnPCMChunkToInt16(chunk pcm.Chunk) []int16 {
	dataChunk, ok := chunk.(*pcm.DataChunk)
	if !ok || len(dataChunk.Data) == 0 {
		return nil
	}
	data := dataChunk.Data
	out := make([]int16, len(data)/2)
	for i := range out {
		lo := uint16(data[i*2])
		hi := uint16(data[i*2+1]) << 8
		out[i] = int16(lo | hi)
	}
	return out
}

// logContext carries connection identity without extending an individual HTTP request.
func (h *PeerConn) logContext() context.Context {
	if h != nil && h.streamLifecycle != nil {
		return h.streamLifecycle.logCtx
	}
	ctx := context.Background()
	if h != nil && h.Conn != nil {
		ctx = gizlog.WithPeerPublicKey(ctx, h.Conn.PublicKey().String())
	}
	return ctx
}
