package gizclaw

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"strings"
	"sync"

	"github.com/GizClaw/gizclaw-go/pkgs/audio/packet"
	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	eventpb "github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/eventproto"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/rpcapi"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/runtime/agenthost"
	"google.golang.org/protobuf/proto"
)

const peerStreamEventHistoryUpdatedLabel = "workspace.history.updated"

const peerStreamEventQueueSize = 256

var (
	errPeerEventStreamAlreadyOpen = errors.New("gizclaw: peer event stream already open")
	errPeerEventStreamClosed      = errors.New("gizclaw: peer event stream closed")
	errPeerEventQueueFull         = errors.New("gizclaw: peer event stream queue full")
)

type peerStreamEventBroker struct {
	mu         sync.Mutex
	subscriber *peerStreamEventSubscriber
}

func newPeerStreamEventBroker() *peerStreamEventBroker {
	return &peerStreamEventBroker{}
}

type peerStreamEventWrite struct {
	event  *eventpb.PeerEvent
	result chan error
}

type peerStreamEventSubscriber struct {
	writer io.Writer
	queue  chan peerStreamEventWrite
	done   chan struct{}
	once   sync.Once
}

func (b *peerStreamEventBroker) Subscribe(w io.Writer) (func(), error) {
	if b == nil || w == nil {
		return func() {}, errPeerEventStreamClosed
	}
	b.mu.Lock()
	if b.subscriber != nil {
		b.mu.Unlock()
		return func() {}, errPeerEventStreamAlreadyOpen
	}
	subscriber := &peerStreamEventSubscriber{
		writer: w,
		queue:  make(chan peerStreamEventWrite, peerStreamEventQueueSize),
		done:   make(chan struct{}),
	}
	b.subscriber = subscriber
	b.mu.Unlock()
	go b.serveSubscriber(subscriber)
	var once sync.Once
	return func() {
		once.Do(func() {
			b.removeSubscriber(subscriber)
		})
	}, nil
}

// Broadcast writes an ordered event and waits until the current stream accepts
// it. Agent output uses this path so transport failures stop that output.
func (b *peerStreamEventBroker) Broadcast(event *eventpb.PeerEvent) error {
	return b.publish(event, true)
}

// Notify queues a best-effort invalidation without waiting on peer I/O.
// Committed domain mutations must not be blocked by a stalled client.
func (b *peerStreamEventBroker) Notify(event *eventpb.PeerEvent) error {
	return b.publish(event, false)
}

func (b *peerStreamEventBroker) publish(event *eventpb.PeerEvent, wait bool) error {
	if b == nil || event == nil {
		return nil
	}
	b.mu.Lock()
	subscriber := b.subscriber
	b.mu.Unlock()
	if subscriber == nil {
		return errPeerEventStreamClosed
	}
	write := peerStreamEventWrite{event: proto.Clone(event).(*eventpb.PeerEvent)}
	if wait {
		write.result = make(chan error, 1)
	}
	if wait {
		select {
		case <-subscriber.done:
			return errPeerEventStreamClosed
		case subscriber.queue <- write:
		}
	} else {
		select {
		case <-subscriber.done:
			return errPeerEventStreamClosed
		case subscriber.queue <- write:
		default:
			return errPeerEventQueueFull
		}
	}
	if write.result == nil {
		return nil
	}
	select {
	case err := <-write.result:
		return err
	case <-subscriber.done:
		select {
		case err := <-write.result:
			return err
		default:
			return errPeerEventStreamClosed
		}
	}
}

func (b *peerStreamEventBroker) serveSubscriber(subscriber *peerStreamEventSubscriber) {
	for {
		select {
		case <-subscriber.done:
			return
		case write := <-subscriber.queue:
			err := writePeerStreamEvent(subscriber.writer, write.event)
			if write.result != nil {
				write.result <- err
			}
			if err != nil {
				b.removeSubscriber(subscriber)
				if closer, ok := subscriber.writer.(io.Closer); ok {
					_ = closer.Close()
				}
				return
			}
		}
	}
}

func (b *peerStreamEventBroker) removeSubscriber(subscriber *peerStreamEventSubscriber) {
	if b == nil || subscriber == nil {
		return
	}
	b.mu.Lock()
	if b.subscriber == subscriber {
		b.subscriber = nil
	}
	subscriber.once.Do(func() { close(subscriber.done) })
	b.mu.Unlock()
}

type peerAgentOutput struct {
	Events *peerStreamEventBroker
	Tracks agenthost.AudioTrackCreator
	// Packets writes one raw Opus packet to the device's Opus track. It
	// serves passthrough routes (agenthost.OpusPassthroughMIME), whose
	// payloads bypass the mixer entirely; nil rejects such routes.
	Packets           func(context.Context, []byte, *packet.OpusTiming, string) error
	Logger            *slog.Logger
	PeerPublicKey     string
	WorkspaceName     func(context.Context) string
	Lifecycle         *peerStreamLifecycle
	LifecycleDisabled bool
}

func (o peerAgentOutput) ConsumeAgentOutput(ctx context.Context, output genx.Stream) error {
	audio := newPeerAudioRouteAggregator()
	loggedRouteErrors := make(map[string]struct{})
	ownedOutput := o.observeAgentOutputStream(output)
	err := (agenthost.MixerOutput{
		Tracks:            o.Tracks,
		WaitForAudioDrain: true,
		Passthrough:       func(chunk *genx.MessageChunk) error { return o.writePassthroughContext(ctx, chunk) },
		OnAudioCutover: func(chunk *genx.MessageChunk) error {
			event, owner := audio.cutoverOwned(chunk)
			if event == nil {
				return nil
			}
			if err := o.Events.Broadcast(event); err != nil {
				return err
			}
			o.Lifecycle.observePeerEventDelivered(ctx, owner, event, o.WorkspaceName)
			return nil
		},
		Observe: func(chunk *genx.MessageChunk) error {
			o.logTerminalRouteError(ctx, chunk, loggedRouteErrors)
			routeEOS := audio.consumeRouteEOS(chunk)
			if routeEOS != nil {
				if err := o.Events.Broadcast(routeEOS); err != nil {
					return err
				}
				o.Lifecycle.observePeerEventDelivered(ctx, chunk, routeEOS, o.WorkspaceName)
			}
			for _, event := range peerStreamEventsFromChunk(chunk) {
				emit, err := audio.consumeChunk(chunk, event)
				if err != nil {
					return err
				}
				if !emit {
					continue
				}
				if err := o.Events.Broadcast(event); err != nil {
					return err
				}
				o.Lifecycle.observePeerEventDelivered(ctx, chunk, event, o.WorkspaceName)
			}
			o.Lifecycle.observeOutputDrained(chunk)
			return nil
		},
	}).ConsumeAgentOutput(ctx, ownedOutput)
	if err != nil {
		o.Lifecycle.finish("agent_output", err)
		return errors.Join(err, o.broadcastAudioAbort(audio, err))
	}
	if err := audio.close(); err != nil {
		o.Lifecycle.finish("agent_output", err)
		return errors.Join(err, o.broadcastAudioAbort(audio, err))
	}
	return nil
}

// writePassthrough forwards the payload of one passthrough chunk straight to
// the device's Opus track. BOS and EOS chunks carry no payload and only
// bracket the route; they are still observed by MixerOutput so the audio
// route aggregator emits the matching Peer Events. Packets are written as
// received: the producer delivers them at source pace and no pacer sits in
// between, so a passthrough route must never share the device track with a
// mixer route.
func (o peerAgentOutput) writePassthroughContext(ctx context.Context, chunk *genx.MessageChunk) error {
	blob, ok := chunk.Part.(*genx.Blob)
	if !ok || blob == nil || len(blob.Data) == 0 {
		return nil
	}
	if o.Packets == nil {
		streamID := ""
		if chunk.Ctrl != nil {
			streamID = chunk.Ctrl.StreamID
		}
		return fmt.Errorf("gizclaw: passthrough audio stream_id=%q has no device packet writer", streamID)
	}
	segment := ""
	if chunk.Ctrl != nil {
		segment = chunk.Ctrl.StreamID
	}
	return o.Packets(ctx, blob.Data, blob.AudioTiming, segment)
}

func (o peerAgentOutput) ObserveAgentRuntimeTerminal(err error) {
	o.Lifecycle.finish("agent_output", err)
}

func (o peerAgentOutput) PrepareAgentOutput(output genx.Stream) {
	o.prepareAgentOutput(output)
}

func (o peerAgentOutput) prepareAgentOutput(output genx.Stream) bool {
	if o.Lifecycle == nil {
		return false
	}
	observer, ok := output.(agenthost.OutputProductionObserver)
	if !ok {
		return false
	}
	return observer.SetOutputProductionObserver(o.Lifecycle.observeOutputProduced)
}

func (o peerAgentOutput) observeAgentOutputStream(output genx.Stream) genx.Stream {
	if output == nil || o.Lifecycle == nil {
		return output
	}
	bindOnNext := !o.prepareAgentOutput(output)
	return &peerLifecycleOutputStream{Stream: output, lifecycle: o.Lifecycle, bindOnNext: bindOnNext}
}

type peerLifecycleOutputStream struct {
	genx.Stream
	lifecycle  *peerStreamLifecycle
	bindOnNext bool
}

func (s *peerLifecycleOutputStream) Next() (*genx.MessageChunk, error) {
	if s == nil || s.Stream == nil {
		return nil, io.ErrClosedPipe
	}
	chunk, err := s.Stream.Next()
	if err == nil && s.bindOnNext {
		s.lifecycle.observeOutputProduced(chunk)
	}
	return chunk, err
}

func (s *peerLifecycleOutputStream) DeferOutputObservation() {
	if observer, ok := s.Stream.(agenthost.OutputObservationStream); ok {
		observer.DeferOutputObservation()
	}
}

func (s *peerLifecycleOutputStream) ObserveOutput(chunk *genx.MessageChunk) {
	if observer, ok := s.Stream.(agenthost.OutputObservationStream); ok {
		observer.ObserveOutput(chunk)
	}
}

func (s *peerLifecycleOutputStream) AbandonOutputObservation(chunk *genx.MessageChunk) {
	if abandoner, ok := s.Stream.(interface {
		AbandonOutputObservation(*genx.MessageChunk)
	}); ok {
		abandoner.AbandonOutputObservation(chunk)
	}
}

func (o peerAgentOutput) logTerminalRouteError(
	ctx context.Context,
	chunk *genx.MessageChunk,
	logged map[string]struct{},
) {
	if chunk == nil || chunk.Ctrl == nil || !chunk.IsEndOfStream() ||
		(strings.TrimSpace(chunk.Ctrl.Error) == "" && strings.TrimSpace(chunk.Ctrl.ErrorCode) == "") ||
		isRouteControlError(chunk.Ctrl) {
		return
	}
	streamID := strings.TrimSpace(chunk.Ctrl.StreamID)
	logKey := streamID
	if logKey == "" {
		logKey = "\x00" + strings.TrimSpace(chunk.Ctrl.Label)
	}
	if _, exists := logged[logKey]; exists {
		return
	}
	logged[logKey] = struct{}{}
	logger := o.Logger
	if logger == nil {
		logger = slog.Default()
	}
	workspaceName := ""
	if !o.LifecycleDisabled && o.WorkspaceName != nil {
		workspaceName = strings.TrimSpace(o.WorkspaceName(ctx))
	}
	code := strings.TrimSpace(chunk.Ctrl.ErrorCode)
	if code == "" {
		code = "STREAM_ERROR"
	}
	attrs := []any{
		"peer_public_key", o.PeerPublicKey,
		"workspace", workspaceName,
		"stream_id_hash", safeStreamIDHash(streamID),
		"stream_label_hash", safeStreamIDHash(chunk.Ctrl.Label),
		"error_code", code,
		"retryable", chunk.Ctrl.ErrorRetryable,
	}
	if message := strings.TrimSpace(chunk.Ctrl.Error); message != "" {
		attrs = append(attrs, "error", message)
	}
	switch chunk.Ctrl.FailureClass {
	case genx.FailureClassProvider, genx.FailureClassTransform:
		attrs = append(attrs, "failure_class", string(chunk.Ctrl.FailureClass))
	}
	if isExpectedTerminalRouteCause(chunk.Ctrl.ErrorCause) {
		logger.WarnContext(ctx, "gizclaw: assistant route failed", attrs...)
		return
	}
	logger.ErrorContext(ctx, "gizclaw: assistant route failed", attrs...)
}

func isExpectedTerminalRouteCause(cause error) bool {
	if cause == nil {
		return false
	}
	if _, _, _, isPublic := genx.PublicErrorDetails(cause); isPublic {
		return false
	}
	if errors.Is(cause, context.Canceled) {
		return true
	}
	expected, ok := errors.AsType[agenthost.ExpectedTerminalError](cause)
	return ok && expected.ExpectedTerminal()
}

func isRouteControlError(ctrl *genx.StreamCtrl) bool {
	if ctrl == nil {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(ctrl.ErrorCode)) {
	case "STREAM_INTERRUPTED", "CANCELED", "CANCELLED", "CONTEXT_CANCELED", "CONTEXT_CANCELLED", "STREAM_CANCELED", "STREAM_CANCELLED":
		return true
	case "":
		switch strings.ToLower(strings.TrimSpace(ctrl.Error)) {
		case "interrupted", context.Canceled.Error():
			return true
		}
		return false
	default:
		return false
	}
}

func isCanceledStreamControl(ctrl *genx.StreamCtrl) bool {
	if ctrl == nil {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(ctrl.ErrorCode)) {
	case "CANCELED", "CANCELLED", "CONTEXT_CANCELED", "CONTEXT_CANCELLED", "STREAM_CANCELED", "STREAM_CANCELLED":
		return true
	case "":
		switch strings.ToLower(strings.TrimSpace(ctrl.Error)) {
		case "canceled", "cancelled", context.Canceled.Error():
			return true
		}
		return false
	default:
		return false
	}
}

type peerStreamExpectedCancelError struct {
	message string
}

var _ agenthost.ExpectedTerminalError = peerStreamExpectedCancelError{}

func (e peerStreamExpectedCancelError) Error() string          { return e.message }
func (e peerStreamExpectedCancelError) ExpectedTerminal() bool { return true }

func (o peerAgentOutput) broadcastAudioAbort(audio *peerAudioRouteAggregator, cause error) error {
	event := audio.abort(cause)
	if event == nil {
		return nil
	}
	return o.Events.Broadcast(event)
}

type peerAudioRouteKey struct {
	streamID string
	mimeType string
}

type peerAudioRoute struct {
	streamID string
	label    string
	owner    *genx.MessageChunk
}

const maxCompletedPeerAudioRoutes = 64

type peerAudioRouteAggregator struct {
	active         map[peerAudioRouteKey]struct{}
	retired        map[peerAudioRouteKey]struct{}
	completed      map[peerAudioRouteKey]struct{}
	completedOrder []peerAudioRouteKey
	epoch          peerAudioRoute
}

func newPeerAudioRouteAggregator() *peerAudioRouteAggregator {
	return &peerAudioRouteAggregator{
		active:    make(map[peerAudioRouteKey]struct{}),
		retired:   make(map[peerAudioRouteKey]struct{}),
		completed: make(map[peerAudioRouteKey]struct{}),
	}
}

func (a *peerAudioRouteAggregator) cutover(chunk *genx.MessageChunk) *eventpb.PeerEvent {
	event, _ := a.cutoverOwned(chunk)
	return event
}

func (a *peerAudioRouteAggregator) cutoverOwned(chunk *genx.MessageChunk) (*eventpb.PeerEvent, *genx.MessageChunk) {
	if a == nil || chunk == nil || chunk.Ctrl == nil || a.epoch.streamID == "" || len(a.active) == 0 {
		return nil, nil
	}
	for key := range a.active {
		a.retired[key] = struct{}{}
	}
	clear(a.active)
	// A barge-in replacement is a normal interruption, which ends the old
	// output with an error-free EOS like every other interrupted route.
	event := &eventpb.PeerEvent{
		Version: eventpb.Version,
		Type:    eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
		Payload: &eventpb.PeerEvent_Eos{Eos: &eventpb.StreamEnd{
			StreamId:        a.epoch.streamID,
			TimestampUnixMs: chunk.Ctrl.Timestamp,
			Kind:            eventpb.StreamKind_STREAM_KIND_AUDIO,
			Label:           a.epoch.label,
		}},
	}
	owner := a.epoch.owner
	a.epoch = peerAudioRoute{}
	return event, owner
}

func (a *peerAudioRouteAggregator) consume(event *eventpb.PeerEvent) (bool, error) {
	return a.consumeChunk(nil, event)
}

func (a *peerAudioRouteAggregator) consumeChunk(chunk *genx.MessageChunk, event *eventpb.PeerEvent) (bool, error) {
	if event == nil || event.StreamKindValue() != eventpb.StreamKind_STREAM_KIND_AUDIO {
		return true, nil
	}
	key, err := peerAudioRouteKeyFromEvent(event)
	if err != nil {
		return false, err
	}
	switch event.Type {
	case eventpb.PeerEventType_PEER_EVENT_TYPE_BOS:
		if _, exists := a.active[key]; exists {
			return false, fmt.Errorf("gizclaw: duplicate audio BOS stream_id=%q mime=%q", key.streamID, key.mimeType)
		}
		a.active[key] = struct{}{}
		if len(a.active) != 1 {
			return false, nil
		}
		a.epoch = peerAudioRoute{streamID: event.StreamID(), label: event.Label(), owner: peerAudioRouteOwner(chunk)}
		normalizePeerOutputAudioEvent(event, a.epoch)
		return true, nil
	case eventpb.PeerEventType_PEER_EVENT_TYPE_EOS:
		if _, exists := a.active[key]; !exists {
			if _, retired := a.retired[key]; retired {
				delete(a.retired, key)
				a.recordCompleted(key)
				return false, nil
			}
			// The Peer can receive EOS before the producer receives its final
			// delivery acknowledgement. A new input may then cancel that same
			// completed route; its late control terminal must be idempotent.
			if _, completed := a.completed[key]; completed && chunk != nil && isRouteControlError(chunk.Ctrl) {
				return false, nil
			}
			return false, fmt.Errorf("gizclaw: unmatched audio EOS stream_id=%q mime=%q", key.streamID, key.mimeType)
		}
		delete(a.active, key)
		a.recordCompleted(key)
		if len(a.active) != 0 {
			return false, nil
		}
		normalizePeerOutputAudioEvent(event, a.epoch)
		a.epoch = peerAudioRoute{}
		return true, nil
	default:
		return true, nil
	}
}

func (a *peerAudioRouteAggregator) recordCompleted(key peerAudioRouteKey) {
	if _, exists := a.completed[key]; exists {
		return
	}
	if a.completed == nil {
		a.completed = make(map[peerAudioRouteKey]struct{})
	}
	if len(a.completedOrder) == maxCompletedPeerAudioRoutes {
		delete(a.completed, a.completedOrder[0])
		copy(a.completedOrder, a.completedOrder[1:])
		a.completedOrder = a.completedOrder[:len(a.completedOrder)-1]
	}
	a.completedOrder = append(a.completedOrder, key)
	a.completed[key] = struct{}{}
}

func peerAudioRouteOwner(chunk *genx.MessageChunk) *genx.MessageChunk {
	if chunk == nil {
		return nil
	}
	owner := &genx.MessageChunk{Role: chunk.Role, Name: chunk.Name}
	if chunk.Ctrl != nil {
		ctrl := *chunk.Ctrl
		owner.Ctrl = &ctrl
	}
	return owner
}

func (a *peerAudioRouteAggregator) consumeRouteEOS(chunk *genx.MessageChunk) *eventpb.PeerEvent {
	if a == nil || chunk == nil || chunk.Part != nil || !chunk.IsEndOfStream() || chunk.Ctrl == nil {
		return nil
	}
	streamID := strings.TrimSpace(chunk.Ctrl.StreamID)
	if streamID == "" {
		return nil
	}
	removed := false
	for key := range a.active {
		if key.streamID == streamID {
			delete(a.active, key)
			a.recordCompleted(key)
			removed = true
		}
	}
	for key := range a.retired {
		if key.streamID == streamID {
			delete(a.retired, key)
		}
	}
	if !removed || len(a.active) != 0 {
		return nil
	}
	event := peerStreamEventFromChunk(chunk, eventpb.PeerEventType_PEER_EVENT_TYPE_EOS, nil)
	normalizePeerOutputAudioEvent(event, a.epoch)
	a.epoch = peerAudioRoute{}
	return event
}

func (a *peerAudioRouteAggregator) close() error {
	if a == nil || len(a.active) == 0 {
		return nil
	}
	return fmt.Errorf("gizclaw: agent output ended with %d open audio route(s)", len(a.active))
}

func (a *peerAudioRouteAggregator) abort(cause error) *eventpb.PeerEvent {
	if a == nil || len(a.active) == 0 || a.epoch.streamID == "" {
		return nil
	}
	message := "agent audio output ended unexpectedly"
	if cause != nil {
		message = cause.Error()
	}
	event := &eventpb.PeerEvent{
		Version: eventpb.Version,
		Type:    eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
		Payload: &eventpb.PeerEvent_Eos{Eos: &eventpb.StreamEnd{
			Error: &eventpb.EventError{
				Code:      "AGENT_AUDIO_OUTPUT_ERROR",
				Message:   message,
				Retryable: true,
			},
		}},
	}
	if code, safe, retryable, ok := genx.PublicErrorDetails(cause); ok {
		event.GetEos().Error.Code = code
		event.GetEos().Error.Message = safe
		event.GetEos().Error.Retryable = retryable
	} else if errors.Is(cause, context.Canceled) {
		// Workspace replacement cancels the old consumer. Its audio still
		// needs an EOS, but cancellation is not a device-visible failure.
		event.GetEos().Error = nil
	}
	normalizePeerOutputAudioEvent(event, a.epoch)
	clear(a.active)
	a.epoch = peerAudioRoute{}
	return event
}

func peerAudioRouteKeyFromEvent(event *eventpb.PeerEvent) (peerAudioRouteKey, error) {
	streamID := strings.TrimSpace(event.StreamID())
	if streamID == "" {
		return peerAudioRouteKey{}, errors.New("gizclaw: audio route requires a stream_id")
	}
	mimeType := ""
	switch event.Type {
	case eventpb.PeerEventType_PEER_EVENT_TYPE_BOS:
		mimeType = event.GetBos().GetMimeType()
	case eventpb.PeerEventType_PEER_EVENT_TYPE_EOS:
		mimeType = event.GetEos().GetMimeType()
	default:
		return peerAudioRouteKey{}, fmt.Errorf("gizclaw: audio route event type %s is not a boundary", event.Type)
	}
	mediaType, params, err := mime.ParseMediaType(mimeType)
	if err != nil {
		return peerAudioRouteKey{}, fmt.Errorf("gizclaw: invalid audio route MIME %q: %w", mimeType, err)
	}
	mediaType = strings.ToLower(mediaType)
	if !strings.HasPrefix(mediaType, "audio/") && mediaType != "application/ogg" {
		return peerAudioRouteKey{}, fmt.Errorf("gizclaw: unsupported audio route MIME %q", mimeType)
	}
	return peerAudioRouteKey{streamID: streamID, mimeType: mime.FormatMediaType(mediaType, params)}, nil
}

func normalizePeerOutputAudioEvent(event *eventpb.PeerEvent, epoch peerAudioRoute) {
	switch event.Type {
	case eventpb.PeerEventType_PEER_EVENT_TYPE_BOS:
		if bos := event.GetBos(); bos != nil {
			bos.StreamId = epoch.streamID
			bos.Label = epoch.label
			bos.Kind = eventpb.StreamKind_STREAM_KIND_AUDIO
			bos.MimeType = ""
			bos.Sequence = 0
		}
	case eventpb.PeerEventType_PEER_EVENT_TYPE_EOS:
		if eos := event.GetEos(); eos != nil {
			eos.StreamId = epoch.streamID
			eos.Label = epoch.label
			eos.Kind = eventpb.StreamKind_STREAM_KIND_AUDIO
			eos.MimeType = ""
			eos.Sequence = 0
		}
	}
}

func readPeerStreamEvent(r io.Reader) (*eventpb.PeerEvent, error) {
	frame, err := rpcapi.ReadFrame(r)
	if err != nil {
		return nil, err
	}
	if frame.Type == rpcapi.FrameTypeEOS {
		return nil, io.EOF
	}
	if frame.Type != rpcapi.FrameTypeBinary {
		return nil, fmt.Errorf("gizclaw: expected peer stream event binary frame, got type %d", frame.Type)
	}
	event := &eventpb.PeerEvent{}
	if err := proto.Unmarshal(frame.Payload, event); err != nil {
		return nil, fmt.Errorf("gizclaw: decode peer stream event: %w", err)
	}
	if err := event.Validate(); err != nil {
		return nil, fmt.Errorf("gizclaw: validate peer stream event: %w", err)
	}
	return event, nil
}

func writePeerStreamEvent(w io.Writer, event *eventpb.PeerEvent) error {
	if event == nil {
		return fmt.Errorf("gizclaw: peer stream event is nil")
	}
	if event.Version == 0 {
		event = proto.Clone(event).(*eventpb.PeerEvent)
		event.Version = eventpb.Version
	}
	if err := event.Validate(); err != nil {
		return fmt.Errorf("gizclaw: validate peer stream event: %w", err)
	}
	data, err := proto.Marshal(event)
	if err != nil {
		return fmt.Errorf("gizclaw: encode peer stream event: %w", err)
	}
	return rpcapi.WriteFrame(w, rpcapi.Frame{Type: rpcapi.FrameTypeBinary, Payload: data})
}

func peerStreamEventToChunk(event *eventpb.PeerEvent) (*genx.MessageChunk, error) {
	if err := event.Validate(); err != nil {
		return nil, err
	}
	ctrl := &genx.StreamCtrl{
		StreamID:  event.StreamID(),
		Label:     event.Label(),
		Timestamp: event.TimestampUnixMilli(),
	}
	switch event.Type {
	case eventpb.PeerEventType_PEER_EVENT_TYPE_BOS:
		ctrl.BeginOfStream = true
		switch event.GetBos().GetInputMode() {
		case eventpb.AudioInputMode_AUDIO_INPUT_MODE_PUSH_TO_TALK:
			ctrl.InputMode = "push-to-talk"
		case eventpb.AudioInputMode_AUDIO_INPUT_MODE_REALTIME:
			ctrl.InputMode = "realtime"
		}
		return peerStreamEventControlChunk(ctrl, event), nil
	case eventpb.PeerEventType_PEER_EVENT_TYPE_EOS:
		ctrl.EndOfStream = true
		if streamErr := event.StreamError(); streamErr != nil {
			ctrl.Error = streamErr.GetMessage()
			ctrl.ErrorCode = streamErr.GetCode()
			ctrl.ErrorRetryable = streamErr.GetRetryable()
			if ctrl.Error == "" {
				ctrl.Error = ctrl.ErrorCode
			}
			if isCanceledStreamControl(ctrl) {
				ctrl.ErrorCause = peerStreamExpectedCancelError{message: ctrl.Error}
			}
		}
		return peerStreamEventControlChunk(ctrl, event), nil
	case eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DELTA:
		return &genx.MessageChunk{Role: genx.RoleUser, Part: genx.Text(event.Text()), Ctrl: ctrl}, nil
	case eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DONE:
		ctrl.EndOfStream = true
		return &genx.MessageChunk{Role: genx.RoleUser, Part: genx.Text(event.Text()), Ctrl: ctrl}, nil
	default:
		return nil, fmt.Errorf("gizclaw: unsupported agent-input peer event type %s", event.Type)
	}
}

func peerStreamEventControlChunk(ctrl *genx.StreamCtrl, event *eventpb.PeerEvent) *genx.MessageChunk {
	chunk := &genx.MessageChunk{Ctrl: ctrl}
	if event.StreamKindValue() == eventpb.StreamKind_STREAM_KIND_TEXT {
		chunk.Part = genx.Text("")
		return chunk
	}
	if blob := peerStreamEventBlobPart(event); blob != nil {
		chunk.Part = blob
	}
	return chunk
}

func peerStreamEventBlobPart(event *eventpb.PeerEvent) *genx.Blob {
	mimeType := ""
	switch event.Type {
	case eventpb.PeerEventType_PEER_EVENT_TYPE_BOS:
		mimeType = event.GetBos().GetMimeType()
	case eventpb.PeerEventType_PEER_EVENT_TYPE_EOS:
		mimeType = event.GetEos().GetMimeType()
	}
	mimeType = strings.TrimSpace(mimeType)
	if mimeType == "" && event.StreamKindValue() == eventpb.StreamKind_STREAM_KIND_AUDIO {
		mimeType = "audio/opus"
	}
	if mimeType == "" {
		return nil
	}
	return &genx.Blob{MIMEType: mimeType}
}

func peerStreamEventsFromChunk(chunk *genx.MessageChunk) []*eventpb.PeerEvent {
	if chunk == nil {
		return nil
	}
	var out []*eventpb.PeerEvent
	if chunk.IsBeginOfStream() {
		out = append(out, peerStreamEventFromChunk(chunk, eventpb.PeerEventType_PEER_EVENT_TYPE_BOS, nil))
	}
	if chunk.Ctrl != nil && chunk.Ctrl.Label == peerStreamEventHistoryUpdatedLabel {
		return out
	}
	if text, ok := chunk.Part.(genx.Text); ok {
		value := string(text)
		if chunk.IsEndOfStream() && chunk.Ctrl != nil && (chunk.Ctrl.Error != "" || chunk.Ctrl.ErrorCode != "") {
			if value != "" {
				out = append(out, peerStreamEventFromChunk(chunk, eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DELTA, &value))
			}
			out = append(out, peerStreamEventFromChunk(chunk, eventpb.PeerEventType_PEER_EVENT_TYPE_EOS, nil))
			return out
		}
		eventType := eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DELTA
		if chunk.IsEndOfStream() {
			eventType = eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DONE
		}
		out = append(out, peerStreamEventFromChunk(chunk, eventType, &value))
		return out
	}
	if chunk.IsEndOfStream() {
		out = append(out, peerStreamEventFromChunk(chunk, eventpb.PeerEventType_PEER_EVENT_TYPE_EOS, nil))
	}
	return out
}

func peerStreamEventFromChunk(chunk *genx.MessageChunk, eventType eventpb.PeerEventType, text *string) *eventpb.PeerEvent {
	ctrl := &genx.StreamCtrl{}
	if chunk != nil && chunk.Ctrl != nil {
		ctrl = chunk.Ctrl
	}
	switch eventType {
	case eventpb.PeerEventType_PEER_EVENT_TYPE_BOS:
		return &eventpb.PeerEvent{
			Version: eventpb.Version,
			Type:    eventType,
			Payload: &eventpb.PeerEvent_Bos{Bos: &eventpb.StreamBegin{
				StreamId:        ctrl.StreamID,
				TimestampUnixMs: ctrl.Timestamp,
				Kind:            peerStreamKindFromChunk(chunk),
				Label:           ctrl.Label,
				MimeType:        chunkMIMEType(chunk),
			}},
		}
	case eventpb.PeerEventType_PEER_EVENT_TYPE_EOS:
		var eventErr *eventpb.EventError
		if (ctrl.Error != "" || ctrl.ErrorCode != "") && !isRouteControlError(ctrl) {
			code := ctrl.ErrorCode
			if code == "" {
				code = "STREAM_ERROR"
			}
			eventErr = &eventpb.EventError{Code: code, Message: ctrl.Error, Retryable: ctrl.ErrorRetryable}
		}
		return &eventpb.PeerEvent{
			Version: eventpb.Version,
			Type:    eventType,
			Payload: &eventpb.PeerEvent_Eos{Eos: &eventpb.StreamEnd{
				StreamId:        ctrl.StreamID,
				TimestampUnixMs: ctrl.Timestamp,
				Kind:            peerStreamKindFromChunk(chunk),
				Label:           ctrl.Label,
				MimeType:        chunkMIMEType(chunk),
				Error:           eventErr,
			}},
		}
	case eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DELTA:
		return &eventpb.PeerEvent{
			Version: eventpb.Version,
			Type:    eventType,
			Payload: &eventpb.PeerEvent_TextDelta{TextDelta: &eventpb.TextDelta{
				StreamId:        ctrl.StreamID,
				TimestampUnixMs: ctrl.Timestamp,
				Label:           ctrl.Label,
				Text:            stringValue(text),
			}},
		}
	case eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DONE:
		return &eventpb.PeerEvent{
			Version: eventpb.Version,
			Type:    eventType,
			Payload: &eventpb.PeerEvent_TextDone{TextDone: &eventpb.TextDone{
				StreamId:        ctrl.StreamID,
				TimestampUnixMs: ctrl.Timestamp,
				Label:           ctrl.Label,
				Text:            stringValue(text),
			}},
		}
	default:
		return nil
	}
}

func peerStreamKindFromChunk(chunk *genx.MessageChunk) eventpb.StreamKind {
	if chunk == nil {
		return eventpb.StreamKind_STREAM_KIND_UNSPECIFIED
	}
	if _, ok := chunk.Part.(genx.Text); ok {
		return eventpb.StreamKind_STREAM_KIND_TEXT
	}
	if blob, ok := chunk.Part.(*genx.Blob); ok {
		mimeType, _, err := mime.ParseMediaType(blob.MIMEType)
		mimeType = strings.ToLower(mimeType)
		switch {
		case err == nil && (strings.HasPrefix(mimeType, "audio/") || mimeType == "application/ogg"):
			return eventpb.StreamKind_STREAM_KIND_AUDIO
		case err == nil && strings.HasPrefix(mimeType, "video/"):
			return eventpb.StreamKind_STREAM_KIND_VIDEO
		}
	}
	return eventpb.StreamKind_STREAM_KIND_UNSPECIFIED
}

func chunkMIMEType(chunk *genx.MessageChunk) string {
	if chunk == nil {
		return ""
	}
	if blob, ok := chunk.Part.(*genx.Blob); ok && blob != nil {
		return blob.MIMEType
	}
	return ""
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func isOpusBlob(blob *genx.Blob) bool {
	if blob == nil {
		return false
	}
	mimeType := strings.ToLower(strings.TrimSpace(blob.MIMEType))
	if i := strings.IndexByte(mimeType, ';'); i >= 0 {
		mimeType = strings.TrimSpace(mimeType[:i])
	}
	return mimeType == "audio/opus"
}

func opusPacketChunk(payload []byte) (*genx.MessageChunk, bool) {
	if len(payload) == 0 {
		return nil, false
	}
	return &genx.MessageChunk{
		Part: &genx.Blob{MIMEType: "audio/opus", Data: append([]byte(nil), payload...)},
		Ctrl: &genx.StreamCtrl{StreamID: "audio"},
	}, true
}

type agentChunkPusher interface {
	Push(context.Context, *genx.MessageChunk) error
}

func pushAgentChunk(ctx context.Context, source agentChunkPusher, chunk *genx.MessageChunk) error {
	if source == nil || chunk == nil {
		return nil
	}
	err := source.Push(ctx, chunk)
	if errors.Is(err, agenthost.ErrNoActiveInput) {
		return nil
	}
	return err
}
