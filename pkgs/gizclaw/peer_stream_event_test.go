package gizclaw

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/audio/codec/opus"
	"github.com/GizClaw/gizclaw-go/pkgs/audio/packet"
	"github.com/GizClaw/gizclaw-go/pkgs/audio/pcm"
	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	eventpb "github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/eventproto"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/rpcapi"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/ai/workflow/agents/sfu"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/runtime/agenthost"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/runtime/peerquota"
	"google.golang.org/protobuf/proto"
)

func TestPeerStreamEventPreservesAudioInputMode(t *testing.T) {
	for _, tc := range []struct {
		mode eventpb.AudioInputMode
		want string
	}{
		{eventpb.AudioInputMode_AUDIO_INPUT_MODE_UNSPECIFIED, ""},
		{eventpb.AudioInputMode_AUDIO_INPUT_MODE_PUSH_TO_TALK, "push-to-talk"},
		{eventpb.AudioInputMode_AUDIO_INPUT_MODE_REALTIME, "realtime"},
	} {
		event := &eventpb.PeerEvent{Version: eventpb.Version, Type: eventpb.PeerEventType_PEER_EVENT_TYPE_BOS, Payload: &eventpb.PeerEvent_Bos{Bos: &eventpb.StreamBegin{StreamId: "capture", Kind: eventpb.StreamKind_STREAM_KIND_AUDIO, InputMode: tc.mode}}}
		chunk, err := peerStreamEventToChunk(event)
		if err != nil || chunk.Ctrl.InputMode != tc.want {
			t.Fatalf("mode %v: chunk=%v err=%v, want %q", tc.mode, chunk, err, tc.want)
		}
	}
}

func TestPeerStreamEventFrameRoundTrip(t *testing.T) {
	event := &eventpb.PeerEvent{
		Version: eventpb.Version,
		Type:    eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DELTA,
		Payload: &eventpb.PeerEvent_TextDelta{TextDelta: &eventpb.TextDelta{
			StreamId: "s1",
			Text:     "hello",
		}},
	}
	var buf bytes.Buffer
	if err := writePeerStreamEvent(&buf, event); err != nil {
		t.Fatalf("writePeerStreamEvent() error = %v", err)
	}
	got, err := readPeerStreamEvent(&buf)
	if err != nil {
		t.Fatalf("readPeerStreamEvent() error = %v", err)
	}
	if !proto.Equal(got, event) {
		t.Fatalf("round trip event = %+v, want %+v", got, event)
	}
}

func TestPeerAudioInputRouteReloadedEventUsesOrderedBrokerFraming(t *testing.T) {
	broker := newPeerStreamEventBroker()
	var output bytes.Buffer
	unsubscribe, err := broker.Subscribe(&output)
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	before := peerInputEvent(eventpb.PeerEventType_PEER_EVENT_TYPE_BOS, "before", nil)
	if err := broker.Broadcast(before); err != nil {
		t.Fatalf("broadcast preceding event: %v", err)
	}
	if err := broker.Broadcast(peerAudioInputRouteReloadedEvent(peerAudioInputRoute{
		streamID: "old-audio",
		mimeType: "audio/opus; rate=16000",
	})); err != nil {
		t.Fatalf("broadcast reload EOS: %v", err)
	}
	first, err := readPeerStreamEvent(&output)
	if err != nil {
		t.Fatalf("read preceding event: %v", err)
	}
	second, err := readPeerStreamEvent(&output)
	if err != nil {
		t.Fatalf("read reload EOS: %v", err)
	}
	eos := second.GetEos()
	streamErr := second.StreamError()
	if first.StreamID() != "before" || second.GetType() != eventpb.PeerEventType_PEER_EVENT_TYPE_EOS || eos.GetStreamId() != "old-audio" || eos.GetKind() != eventpb.StreamKind_STREAM_KIND_AUDIO || eos.GetLabel() != "user" || eos.GetMimeType() != "audio/opus" || streamErr.GetCode() != inputRouteReloadedCode || streamErr.GetMessage() != inputRouteReloadedMessage || !streamErr.GetRetryable() {
		t.Fatalf("ordered reload events = first:%#v second:%#v", first, second)
	}
}

func TestPeerAgentOutputLifecycleRecordsFirstOutputAndTerminal(t *testing.T) {
	capture := &slogCapture{}
	lifecycle := newPeerStreamLifecycle(slog.New(capture), "session-1", "peer-1")
	const untrustedStreamID = "output-secret-Bearer-credential"
	output := &peerStreamSliceStream{chunks: []*genx.MessageChunk{
		{Part: genx.Text("hello"), Ctrl: &genx.StreamCtrl{StreamID: untrustedStreamID, BeginOfStream: true}},
		{Part: genx.Text("world"), Ctrl: &genx.StreamCtrl{StreamID: untrustedStreamID}},
	}, doneErr: genx.ErrDone}
	consumer := peerAgentOutput{
		Lifecycle: lifecycle,
		WorkspaceName: func(context.Context) string {
			return "workspace-1"
		},
	}
	if err := consumer.ConsumeAgentOutput(t.Context(), output); err != nil {
		t.Fatalf("ConsumeAgentOutput() error = %v", err)
	}
	consumer.ObserveAgentRuntimeTerminal(errors.New("agenthost: unexpected output end"))

	records := capturedLifecycleRecords(t, capture)
	if len(records) != 2 {
		t.Fatalf("lifecycle records = %d, want first output and terminal", len(records))
	}
	first := lifecycleRecordAttrs(records[0])
	if first["stage"] != "output_first_event" || first["workspace_name"] != "workspace-1" || first["stream_id_hash"] != safeStreamIDHash(untrustedStreamID) {
		t.Fatalf("first output lifecycle = %#v", first)
	}
	if strings.Contains(fmt.Sprint(first), untrustedStreamID) {
		t.Fatalf("first output lifecycle exposed raw stream ID: %#v", first)
	}
	terminal := lifecycleRecordAttrs(records[1])
	if terminal["component"] != "agent_output" || terminal["result"] != "runtime_error" || terminal["reason"] != "internal_error" || terminal["last_stage"] != "output_first_event" || terminal["output_event_observed"] != true {
		t.Fatalf("Agent output terminal = %#v", terminal)
	}
}

func TestPeerAgentOutputLifecycleLocalizesZeroOutput(t *testing.T) {
	capture := &slogCapture{}
	lifecycle := newPeerStreamLifecycle(slog.New(capture), "session-zero", "peer-zero")
	consumer := peerAgentOutput{Lifecycle: lifecycle}
	if err := consumer.ConsumeAgentOutput(
		t.Context(),
		&peerStreamSliceStream{doneErr: genx.ErrDone},
	); err != nil {
		t.Fatalf("ConsumeAgentOutput() error = %v", err)
	}
	if records := capturedLifecycleRecords(t, capture); len(records) != 0 {
		t.Fatalf("clean consumer completion recorded a terminal before AgentHost classification: %#v", records)
	}
	consumer.ObserveAgentRuntimeTerminal(errors.New("agenthost: unexpected output end"))
	records := capturedLifecycleRecords(t, capture)
	if len(records) != 1 {
		t.Fatalf("lifecycle records = %d, want terminal only", len(records))
	}
	terminal := lifecycleRecordAttrs(records[0])
	if terminal["component"] != "agent_output" || terminal["result"] != "runtime_error" || terminal["reason"] != "internal_error" || terminal["last_stage"] != "" || terminal["output_event_observed"] != false {
		t.Fatalf("zero-output terminal = %#v", terminal)
	}
}

func TestPeerAgentOutputDoesNotMarkDeliveryWhenPeerBroadcastFails(t *testing.T) {
	capture := &slogCapture{}
	lifecycle := newPeerStreamLifecycle(slog.New(capture), "session-delivery-failure", "peer-delivery-failure")
	lifecycle.observeInput(peerInputEvent(eventpb.PeerEventType_PEER_EVENT_TYPE_BOS, "input-delivery-failure", nil))
	output := &peerStreamSliceStream{chunks: []*genx.MessageChunk{{
		Role: genx.RoleModel,
		Part: genx.Text("private assistant"),
		Ctrl: &genx.StreamCtrl{StreamID: "output-delivery-failure", Label: "assistant"},
	}}, doneErr: genx.ErrDone}
	attachTestResponseEpoch("input-delivery-failure", output.chunks[0])
	err := (peerAgentOutput{
		Events:    newPeerStreamEventBroker(),
		Lifecycle: lifecycle,
	}).ConsumeAgentOutput(t.Context(), output)
	if !errors.Is(err, errPeerEventStreamClosed) {
		t.Fatalf("ConsumeAgentOutput() error = %v, want closed Peer event stream", err)
	}

	var produced, delivered, terminal map[string]any
	for _, record := range capturedTurnLifecycleRecords(t, capture) {
		attrs := lifecycleRecordAttrs(record)
		switch attrs["stage"] {
		case "agent_output_produced":
			produced = attrs
		case "agent_output_delivered":
			delivered = attrs
		case "agent_terminal":
			terminal = attrs
		}
	}
	if produced["output_modality"] != "assistant_text" || delivered != nil {
		t.Fatalf("delivery boundary produced=%#v delivered=%#v", produced, delivered)
	}
	if terminal["terminal_class"] != "stream_error" || terminal["delivered_modalities"] != "" {
		t.Fatalf("delivery failure terminal = %#v", terminal)
	}
	if records := capturedConversationContentRecords(t, capture); len(records) != 0 {
		t.Fatalf("undelivered assistant content records = %d, want 0", len(records))
	}
}

func TestPeerAgentOutputLifecycleBoundsPerTurnChunkLogs(t *testing.T) {
	capture := &slogCapture{}
	lifecycle := newPeerStreamLifecycle(slog.New(capture), "session-output", "peer-output")
	lifecycle.observeInput(peerInputEvent(eventpb.PeerEventType_PEER_EVENT_TYPE_BOS, "input-output", nil))
	chunks := []*genx.MessageChunk{{
		Part: genx.Text("begin"),
		Ctrl: &genx.StreamCtrl{StreamID: "assistant-output", BeginOfStream: true},
	}}
	for range 100 {
		chunks = append(chunks, &genx.MessageChunk{
			Part: genx.Text("delta"), Ctrl: &genx.StreamCtrl{StreamID: "assistant-output"},
		})
	}
	chunks = append(chunks, &genx.MessageChunk{
		Part: genx.Text(""), Ctrl: &genx.StreamCtrl{StreamID: "assistant-output", EndOfStream: true},
	})
	epoch := genx.NewResponseEpoch("input-output")
	for _, chunk := range chunks {
		attachTestResponseEpochWith(epoch, chunk)
	}
	chunks[len(chunks)-1].Ctrl.ResponseEpochEnd = true
	if err := (peerAgentOutput{Lifecycle: lifecycle}).ConsumeAgentOutput(
		t.Context(),
		&peerStreamSliceStream{chunks: chunks, doneErr: genx.ErrDone},
	); err != nil {
		t.Fatalf("ConsumeAgentOutput() error = %v", err)
	}
	var outputStages []string
	var terminal map[string]any
	for _, record := range capturedTurnLifecycleRecords(t, capture) {
		attrs := lifecycleRecordAttrs(record)
		if attrs["component"] == "agent_output" {
			outputStages = append(outputStages, attrs["stage"].(string))
			if attrs["output_stream_id_hash"] != safeStreamIDHash("assistant-output") {
				t.Fatalf("output lifecycle = %#v", attrs)
			}
		}
		if attrs["stage"] == "turn_terminal" {
			terminal = attrs
		}
	}
	if !slices.Equal(outputStages, []string{"output_first_event", "output_terminal"}) {
		t.Fatalf("output stages = %v, want one first and one terminal", outputStages)
	}
	for key, want := range map[string]string{
		"produced_modalities":      "assistant_text,assistant_eos",
		"delivered_modalities":     "assistant_text,assistant_eos",
		"source_part_classes":      "text",
		"source_label_classes":     "empty",
		"peer_event_types":         "bos,text_delta,text_done",
		"peer_event_kinds":         "text,unspecified",
		"peer_event_label_classes": "empty",
	} {
		if got := terminal[key]; got != want {
			t.Errorf("terminal.%s = %#v, want %q; terminal=%#v", key, got, want, terminal)
		}
	}
}

func TestPeerAgentOutputBindsProducerBeforeConcurrentReplacement(t *testing.T) {
	capture := &slogCapture{}
	lifecycle := newPeerStreamLifecycle(slog.New(capture), "session-producer-race", "peer-producer-race")
	lifecycle.observeInput(peerInputEvent(eventpb.PeerEventType_PEER_EVENT_TYPE_BOS, "input-old", nil))
	stream := &peerProductionObservedStream{
		chunk: &genx.MessageChunk{
			Part: genx.Text("delayed"), Ctrl: &genx.StreamCtrl{StreamID: "output-old", BeginOfStream: true},
		},
		produced: make(chan struct{}),
		release:  make(chan struct{}),
	}
	attachTestResponseEpoch("input-old", stream.chunk)
	done := make(chan error, 1)
	go func() {
		done <- (peerAgentOutput{Lifecycle: lifecycle}).ConsumeAgentOutput(t.Context(), stream)
	}()
	select {
	case <-stream.produced:
	case <-time.After(time.Second):
		t.Fatal("producer did not publish output")
	}
	lifecycle.observeInput(peerInputEvent(eventpb.PeerEventType_PEER_EVENT_TYPE_BOS, "input-new", nil))
	close(stream.release)
	if err := <-done; err != nil {
		t.Fatalf("ConsumeAgentOutput() error = %v", err)
	}

	var output map[string]any
	for _, record := range capturedTurnLifecycleRecords(t, capture) {
		attrs := lifecycleRecordAttrs(record)
		if attrs["stage"] == "output_first_event" {
			output = attrs
		}
	}
	if output["turn_index"] != uint64(1) || output["output_stream_id_hash"] != safeStreamIDHash("output-old") {
		t.Fatalf("producer-bound output = %#v", output)
	}
}

func TestPeerAudioRouteOwnerDropsPayload(t *testing.T) {
	epoch := genx.NewResponseEpoch("input")
	chunk := &genx.MessageChunk{
		Role:     genx.RoleModel,
		Name:     "assistant",
		Part:     &genx.Blob{MIMEType: "audio/opus", Data: []byte("private audio")},
		ToolCall: &genx.ToolCall{ID: "private-tool"},
		Ctrl:     &genx.StreamCtrl{StreamID: "output", Label: "assistant", ResponseEpoch: epoch},
	}
	owner := peerAudioRouteOwner(chunk)
	if owner == nil || owner == chunk || owner.Role != chunk.Role || owner.Name != chunk.Name || owner.Part != nil || owner.ToolCall != nil {
		t.Fatalf("audio route owner = %#v", owner)
	}
	if owner.Ctrl == chunk.Ctrl || owner.Ctrl.ResponseEpoch != epoch || owner.Ctrl.StreamID != "output" {
		t.Fatalf("audio route owner ctrl = %#v", owner.Ctrl)
	}
}

type peerProductionObservedStream struct {
	chunk    *genx.MessageChunk
	produced chan struct{}
	release  chan struct{}
	observe  func(*genx.MessageChunk)
	once     sync.Once
}

func TestPeerAgentOutputWithoutLifecycleInstallsNoObservation(t *testing.T) {
	stream := &peerProductionObservedStream{}
	consumer := peerAgentOutput{}
	if consumer.prepareAgentOutput(stream) {
		t.Fatal("disabled lifecycle reported a production observer")
	}
	if stream.observe != nil {
		t.Fatal("disabled lifecycle installed a production callback")
	}
	if got := consumer.observeAgentOutputStream(stream); got != stream {
		t.Fatalf("disabled output type = %T, want underlying %T", got, stream)
	}
}

func (s *peerProductionObservedStream) SetOutputProductionObserver(observe func(*genx.MessageChunk)) bool {
	s.observe = observe
	return true
}

func (s *peerProductionObservedStream) Next() (*genx.MessageChunk, error) {
	first := false
	s.once.Do(func() { first = true })
	if !first {
		return nil, genx.ErrDone
	}
	if s.observe != nil {
		s.observe(s.chunk)
	}
	close(s.produced)
	<-s.release
	return s.chunk, nil
}

func (s *peerProductionObservedStream) Close() error               { return nil }
func (s *peerProductionObservedStream) CloseWithError(error) error { return nil }

func TestPeerStreamEventRejectsJSONFrame(t *testing.T) {
	payload := []byte(`{"v":1,"type":"text.delta","stream_id":"s1","text":"hello"}`)
	var buf bytes.Buffer
	if err := rpcapi.WriteFrame(&buf, rpcapi.Frame{Type: rpcapi.FrameTypeJSON, Payload: payload}); err != nil {
		t.Fatalf("WriteFrame() error = %v", err)
	}
	if _, err := readPeerStreamEvent(&buf); err == nil {
		t.Fatal("readPeerStreamEvent() accepted legacy JSON frame")
	}
}

func TestPeerStreamEventBrokerAllowsOneConnectionStream(t *testing.T) {
	broker := newPeerStreamEventBroker()
	first := &bytes.Buffer{}
	unsubscribe, err := broker.Subscribe(first)
	if err != nil {
		t.Fatalf("Subscribe(first) error = %v", err)
	}
	defer unsubscribe()

	if _, err := broker.Subscribe(&bytes.Buffer{}); !errors.Is(err, errPeerEventStreamAlreadyOpen) {
		t.Fatalf("Subscribe(second) error = %v, want errPeerEventStreamAlreadyOpen", err)
	}
}

func TestPeerStreamEventBrokerNotificationDoesNotWaitForPeerWrite(t *testing.T) {
	writer := &peerStreamBlockingWriter{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	broker := newPeerStreamEventBroker()
	unsubscribe, err := broker.Subscribe(writer)
	if err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	defer unsubscribe()
	t.Cleanup(func() { close(writer.release) })
	event := &eventpb.PeerEvent{
		Version: eventpb.Version,
		Type:    eventpb.PeerEventType_PEER_EVENT_TYPE_WORKSPACE_HISTORY_UPDATED,
		Payload: &eventpb.PeerEvent_WorkspaceHistoryUpdated{
			WorkspaceHistoryUpdated: &eventpb.WorkspaceHistoryUpdated{
				WorkspaceName: "workspace-a",
				WorkspaceKind: eventpb.WorkspaceKind_WORKSPACE_KIND_WORKFLOW,
			},
		},
	}

	returned := make(chan error, 1)
	go func() { returned <- broker.Notify(event) }()
	select {
	case err := <-returned:
		if err != nil {
			t.Fatalf("Notify() error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Notify() blocked on peer write")
	}
	select {
	case <-writer.started:
	case <-time.After(time.Second):
		t.Fatal("subscriber writer did not receive notification")
	}
}

func TestPeerStreamEventBrokerReliableBroadcastWaitsForQueueCapacity(t *testing.T) {
	writer := &peerStreamBlockingWriter{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	broker := newPeerStreamEventBroker()
	unsubscribe, err := broker.Subscribe(writer)
	if err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	defer unsubscribe()
	event := &eventpb.PeerEvent{
		Version: eventpb.Version,
		Type:    eventpb.PeerEventType_PEER_EVENT_TYPE_WORKSPACE_HISTORY_UPDATED,
		Payload: &eventpb.PeerEvent_WorkspaceHistoryUpdated{
			WorkspaceHistoryUpdated: &eventpb.WorkspaceHistoryUpdated{
				WorkspaceName: "workspace-a",
				WorkspaceKind: eventpb.WorkspaceKind_WORKSPACE_KIND_WORKFLOW,
			},
		},
	}
	if err := broker.Notify(event); err != nil {
		t.Fatalf("Notify(first) error = %v", err)
	}
	select {
	case <-writer.started:
	case <-time.After(time.Second):
		t.Fatal("subscriber writer did not start")
	}
	for index := range peerStreamEventQueueSize {
		if err := broker.Notify(event); err != nil {
			t.Fatalf("Notify(%d) error = %v", index, err)
		}
	}

	returned := make(chan error, 1)
	go func() { returned <- broker.Broadcast(event) }()
	select {
	case err := <-returned:
		t.Fatalf("Broadcast() returned before queue capacity was available: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	close(writer.release)
	select {
	case err := <-returned:
		if err != nil {
			t.Fatalf("Broadcast() error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Broadcast() did not resume after queue capacity became available")
	}
}

type peerStreamBlockingWriter struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *peerStreamBlockingWriter) Write(data []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return len(data), nil
}

func TestPeerStreamEventChunkMapping(t *testing.T) {
	const (
		label     = "mic"
		streamID  = "s1"
		text      = "hello"
		timestamp = int64(123)
	)
	event := &eventpb.PeerEvent{
		Version: eventpb.Version,
		Type:    eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DELTA,
		Payload: &eventpb.PeerEvent_TextDelta{TextDelta: &eventpb.TextDelta{
			StreamId:        streamID,
			Label:           label,
			Text:            text,
			TimestampUnixMs: timestamp,
		}},
	}
	chunk, err := peerStreamEventToChunk(event)
	if err != nil {
		t.Fatalf("peerStreamEventToChunk() error = %v", err)
	}
	if chunk.Role != genx.RoleUser || string(chunk.Part.(genx.Text)) != text || chunk.Ctrl.StreamID != streamID || chunk.Ctrl.Label != label || chunk.Ctrl.Timestamp != timestamp {
		t.Fatalf("chunk = %#v, want mapped text event", chunk)
	}
	events := peerStreamEventsFromChunk(chunk)
	if len(events) != 1 {
		t.Fatalf("events len = %d, want 1", len(events))
	}
	got := events[0]
	if got.Type != eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DELTA || got.Text() != text || got.StreamID() != streamID {
		t.Fatalf("event from chunk = %+v", got)
	}
	if got.Label() != label {
		t.Fatalf("event label = %q, want %q", got.Label(), label)
	}

	errorMessage := "mime changed"
	eos, err := peerStreamEventToChunk(&eventpb.PeerEvent{
		Version: eventpb.Version,
		Type:    eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
		Payload: &eventpb.PeerEvent_Eos{Eos: &eventpb.StreamEnd{
			StreamId: streamID,
			Error:    &eventpb.EventError{Code: "MIME_CHANGED", Message: errorMessage},
		}},
	})
	if err != nil {
		t.Fatalf("eos peerStreamEventToChunk() error = %v", err)
	}
	if !eos.IsEndOfStream() || eos.Ctrl.Error != errorMessage {
		t.Fatalf("eos chunk = %#v, want end of stream", eos)
	}
	events = peerStreamEventsFromChunk(eos)
	if len(events) != 1 || events[0].StreamError().GetMessage() != errorMessage {
		t.Fatalf("event error = %+v, want %q", events, errorMessage)
	}

	mimeType := "audio/opus"
	audioEOS, err := peerStreamEventToChunk(&eventpb.PeerEvent{
		Version: eventpb.Version,
		Type:    eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
		Payload: &eventpb.PeerEvent_Eos{Eos: &eventpb.StreamEnd{
			StreamId: streamID,
			Kind:     eventpb.StreamKind_STREAM_KIND_AUDIO,
			MimeType: mimeType,
		}},
	})
	if err != nil {
		t.Fatalf("audio eos peerStreamEventToChunk() error = %v", err)
	}
	blob, ok := audioEOS.Part.(*genx.Blob)
	if !ok || blob.MIMEType != mimeType || len(blob.Data) != 0 || !audioEOS.IsEndOfStream() {
		t.Fatalf("audio eos chunk = %#v, want empty audio EOS blob", audioEOS)
	}

	lastUpdated := time.Date(2026, 6, 22, 12, 0, 0, 123000000, time.UTC)
	_, err = peerStreamEventToChunk(&eventpb.PeerEvent{
		Version: eventpb.Version,
		Type:    eventpb.PeerEventType_PEER_EVENT_TYPE_WORKSPACE_HISTORY_UPDATED,
		Payload: &eventpb.PeerEvent_WorkspaceHistoryUpdated{WorkspaceHistoryUpdated: &eventpb.WorkspaceHistoryUpdated{
			WorkspaceName:       "demo",
			WorkspaceKind:       eventpb.WorkspaceKind_WORKSPACE_KIND_WORKFLOW,
			LastUpdatedAtUnixMs: lastUpdated.UnixMilli(),
		}},
	})
	if err == nil {
		t.Fatal("resource invalidation was accepted as agent input")
	}
}

func TestPeerAgentOutputDecodesOpusIntoPCMTrack(t *testing.T) {
	const frameSize = 960
	encoder, err := opus.NewEncoder(48000, 1, opus.ApplicationAudio)
	if err != nil {
		t.Fatalf("NewEncoder() error = %v", err)
	}
	defer encoder.Close()
	// Agent audio opens its track at the first audible sample, so the frame
	// carries a tone rather than digital silence.
	frame := make([]int16, frameSize)
	for i := range frame {
		frame[i] = 8000
		if i%48 >= 24 {
			frame[i] = -8000
		}
	}
	packet, err := encoder.Encode(frame, frameSize)
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	tracks := &peerStreamFakeTracks{createdCh: make(chan struct{}, 1)}
	output := &peerStreamSliceStream{chunks: []*genx.MessageChunk{
		{
			Part: &genx.Blob{MIMEType: "audio/opus", Data: packet},
			Ctrl: &genx.StreamCtrl{StreamID: "answer"},
		},
	}, doneErr: genx.ErrDone}
	done := make(chan error, 1)
	go func() {
		done <- (peerAgentOutput{Events: newPeerStreamEventBroker(), Tracks: tracks}).ConsumeAgentOutput(context.Background(), output)
	}()
	<-tracks.createdCh
	if err := waitPeerAgentOutputDrain(t, tracks.mixer, done); err != nil {
		t.Fatalf("ConsumeAgentOutput() error = %v", err)
	}
	if tracks.created != 1 || len(tracks.track.chunks) != 1 {
		t.Fatalf("tracks created=%d chunks=%d, want 1/1", tracks.created, len(tracks.track.chunks))
	}
	if got := tracks.track.chunks[0].Format(); got != pcm.L16Mono48K {
		t.Fatalf("decoded format = %v, want %v", got, pcm.L16Mono48K)
	}
}

func TestPeerAgentOutputLogsTerminalRouteErrorAndContinues(t *testing.T) {
	const providerErrorDetail = "upstream model stream failed: 503 service unavailable"
	var events bytes.Buffer
	broker := newPeerStreamEventBroker()
	unsubscribe, err := broker.Subscribe(&events)
	if err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	defer unsubscribe()
	capture := &slogCapture{}
	output := &peerStreamSliceStream{chunks: []*genx.MessageChunk{
		{
			Part: genx.Text(""),
			Ctrl: &genx.StreamCtrl{
				StreamID: "failed-turn", Label: "assistant", EndOfStream: true,
				Error: providerErrorDetail, ErrorCode: "MEMORY_UNAVAILABLE", ErrorRetryable: true,
			},
		},
		{Part: genx.Text(""), Ctrl: &genx.StreamCtrl{StreamID: "later-turn", Label: "assistant", BeginOfStream: true}},
		{Part: genx.Text("recovered"), Ctrl: &genx.StreamCtrl{StreamID: "later-turn", Label: "assistant"}},
	}, doneErr: genx.ErrDone}
	err = (peerAgentOutput{
		Events: broker, Logger: slog.New(capture), PeerPublicKey: "peer-key",
		WorkspaceName: func(context.Context) string { return "workspace-a" },
		Lifecycle: newPeerStreamLifecycle(
			slog.New(slog.NewTextHandler(io.Discard, nil)),
			"session-a",
			"peer-key",
		),
	}).ConsumeAgentOutput(t.Context(), output)
	if err != nil {
		t.Fatalf("ConsumeAgentOutput() error = %v", err)
	}
	failedEOS, err := readPeerStreamEvent(&events)
	if err != nil {
		t.Fatalf("read failed EOS: %v", err)
	}
	laterBOS, err := readPeerStreamEvent(&events)
	if err != nil {
		t.Fatalf("read later BOS: %v", err)
	}
	laterText, err := readPeerStreamEvent(&events)
	if err != nil {
		t.Fatalf("read later BOS text marker: %v", err)
	}
	laterText, err = readPeerStreamEvent(&events)
	if err != nil {
		t.Fatalf("read later text: %v", err)
	}
	if got := failedEOS.GetEos().GetError(); got.GetCode() != "MEMORY_UNAVAILABLE" || got.GetMessage() != providerErrorDetail {
		t.Errorf("failed EOS error = %#v", got)
	}
	if laterBOS.GetType() != eventpb.PeerEventType_PEER_EVENT_TYPE_BOS {
		t.Errorf("later BOS type = %s", laterBOS.GetType())
	}
	if got := laterText.GetTextDelta().GetText(); got != "recovered" {
		t.Errorf("later text = %q", got)
	}
	if events.Len() != 0 {
		t.Fatalf("unexpected duplicate output events: %d bytes", events.Len())
	}
	record, attrs := onlyCapturedRecord(t, capture)
	if record.Level != slog.LevelError || record.Message != "gizclaw: assistant route failed" {
		t.Fatalf("record = (%v, %q)", record.Level, record.Message)
	}
	if len(attrs) != 7 {
		t.Fatalf("route error log attributes = %#v, want correlation, error, and message fields", attrs)
	}
	for key, want := range map[string]any{
		"peer_public_key": "peer-key", "workspace": "workspace-a",
		"stream_id_hash": safeStreamIDHash("failed-turn"), "stream_label_hash": safeStreamIDHash("assistant"),
		"error_code": "MEMORY_UNAVAILABLE", "retryable": true, "error": providerErrorDetail,
	} {
		if got := attrs[key]; got != want {
			t.Errorf("%s = %#v, want %#v", key, got, want)
		}
	}
	if strings.Contains(fmt.Sprint(attrs), "failed-turn") || strings.Contains(fmt.Sprint(attrs), "label=assistant") {
		t.Fatalf("route error log exposed a raw stream identifier: %#v", attrs)
	}
}

func TestPeerAgentOutputRouteErrorOmitsAbsentOptionalFields(t *testing.T) {
	capture := &slogCapture{}
	output := peerAgentOutput{Logger: slog.New(capture)}
	output.logTerminalRouteError(t.Context(), &genx.MessageChunk{
		Part: genx.Text(""),
		Ctrl: &genx.StreamCtrl{
			StreamID: "coded-turn", Label: "assistant", EndOfStream: true,
			ErrorCode: "PROVIDER_ERROR",
		},
	}, make(map[string]struct{}))
	_, attrs := onlyCapturedRecord(t, capture)
	if len(attrs) != 6 {
		t.Fatalf("code-only route error attributes = %#v, want the six always-present fields", attrs)
	}
	if _, exists := attrs["error"]; exists {
		t.Errorf("empty terminal error produced an error attribute: %#v", attrs)
	}
	if _, exists := attrs["failure_class"]; exists {
		t.Errorf("absent failure class produced a failure_class attribute: %#v", attrs)
	}
}

func TestPeerAgentOutputRouteErrorLogsOnlyClosedFailureClasses(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		class genx.FailureClass
		want  any
	}{
		{name: "provider", class: genx.FailureClassProvider, want: "provider"},
		{name: "transform", class: genx.FailureClassTransform, want: "transform"},
		{name: "unknown", class: genx.FailureClass("provider-network"), want: nil},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			capture := &slogCapture{}
			output := peerAgentOutput{Logger: slog.New(capture)}
			output.logTerminalRouteError(t.Context(), &genx.MessageChunk{
				Part: genx.Text(""),
				Ctrl: &genx.StreamCtrl{
					StreamID: "classified-turn", Label: "assistant", EndOfStream: true,
					Error: "provider failed", FailureClass: testCase.class,
				},
			}, make(map[string]struct{}))
			_, attrs := onlyCapturedRecord(t, capture)
			if got := attrs["failure_class"]; got != testCase.want {
				t.Fatalf("failure_class = %#v, want %#v", got, testCase.want)
			}
			if got := attrs["error_code"]; got != "STREAM_ERROR" {
				t.Errorf("uncoded terminal error_code = %#v, want STREAM_ERROR", got)
			}
		})
	}
}

func TestPeerAgentOutputDisabledLifecycleRouteErrorSkipsWorkspaceLookup(t *testing.T) {
	capture := &slogCapture{}
	workspaceCalled := false
	output := peerAgentOutput{
		Logger:            slog.New(capture),
		LifecycleDisabled: true,
		WorkspaceName: func(context.Context) string {
			workspaceCalled = true
			return "private-workspace"
		},
	}
	output.logTerminalRouteError(t.Context(), &genx.MessageChunk{
		Part: genx.Text(""),
		Ctrl: &genx.StreamCtrl{
			StreamID: "failed-turn", Label: "assistant", EndOfStream: true,
			Error: "provider failed", ErrorCode: "PROVIDER_ERROR",
		},
	}, make(map[string]struct{}))
	if workspaceCalled {
		t.Fatal("disabled lifecycle resolved the route-error Workspace callback")
	}
	_, attrs := onlyCapturedRecord(t, capture)
	if got := attrs["workspace"]; got != "" {
		t.Fatalf("disabled route-error workspace = %#v, want empty", got)
	}
}

func TestPeerAgentOutputOrdinaryPeerRouteErrorKeepsWorkspaceLookup(t *testing.T) {
	capture := &slogCapture{}
	workspaceCalled := false
	output := peerAgentOutput{
		Logger: slog.New(capture),
		WorkspaceName: func(context.Context) string {
			workspaceCalled = true
			return "ordinary-workspace"
		},
	}
	output.logTerminalRouteError(t.Context(), &genx.MessageChunk{
		Part: genx.Text(""),
		Ctrl: &genx.StreamCtrl{
			StreamID: "failed-turn", Label: "assistant", EndOfStream: true,
			Error: "provider failed", ErrorCode: "PROVIDER_ERROR",
		},
	}, make(map[string]struct{}))
	if !workspaceCalled {
		t.Fatal("ordinary Peer route error did not resolve the Workspace callback")
	}
	_, attrs := onlyCapturedRecord(t, capture)
	if got := attrs["workspace"]; got != "ordinary-workspace" {
		t.Fatalf("ordinary route-error workspace = %#v, want ordinary-workspace", got)
	}
}

func TestPeerAgentOutputLogsMultiChannelRouteErrorOnce(t *testing.T) {
	capture := &slogCapture{}
	output := peerAgentOutput{Logger: slog.New(capture)}
	logged := make(map[string]struct{})
	for _, part := range []genx.Part{genx.Text(""), &genx.Blob{MIMEType: "audio/opus"}} {
		output.logTerminalRouteError(t.Context(), &genx.MessageChunk{
			Part: part,
			Ctrl: &genx.StreamCtrl{
				StreamID: "failed-turn", Label: "assistant", EndOfStream: true,
				Error: "provider failed", FailureClass: genx.FailureClassProvider,
			},
		}, logged)
	}
	capture.mu.Lock()
	defer capture.mu.Unlock()
	if len(capture.records) != 1 {
		t.Fatalf("multi-channel route error records = %d, want 1", len(capture.records))
	}
}

func TestPeerAgentOutputDoesNotLogLifecycleControlEOS(t *testing.T) {
	capture := &slogCapture{}
	output := &peerStreamSliceStream{chunks: []*genx.MessageChunk{
		{Part: genx.Text(""), Ctrl: &genx.StreamCtrl{StreamID: "replaced-turn", Label: "assistant", EndOfStream: true, Error: "interrupted"}},
		{Part: genx.Text(""), Ctrl: &genx.StreamCtrl{StreamID: "canceled-turn", Label: "assistant", EndOfStream: true, Error: context.Canceled.Error()}},
		{Part: genx.Text(""), Ctrl: &genx.StreamCtrl{StreamID: "coded-cancel", Label: "assistant", EndOfStream: true, Error: "route closed", ErrorCode: "STREAM_CANCELED"}},
	}, doneErr: genx.ErrDone}
	if err := (peerAgentOutput{Logger: slog.New(capture)}).ConsumeAgentOutput(t.Context(), output); err != nil {
		t.Fatalf("ConsumeAgentOutput() error = %v", err)
	}
	capture.mu.Lock()
	defer capture.mu.Unlock()
	if len(capture.records) != 0 {
		t.Fatalf("lifecycle control records = %d, want 0", len(capture.records))
	}
}

func TestPeerAgentOutputRejectsMalformedOgg(t *testing.T) {
	tracks := &peerStreamFakeTracks{createdCh: make(chan struct{}, 1)}
	output := &peerStreamSliceStream{chunks: []*genx.MessageChunk{
		{
			Part: &genx.Blob{MIMEType: "audio/ogg; codecs=opus", Data: []byte("OggS")},
			Ctrl: &genx.StreamCtrl{StreamID: "answer", EndOfStream: true},
		},
	}, doneErr: genx.ErrDone}
	err := (peerAgentOutput{Events: newPeerStreamEventBroker(), Tracks: tracks}).ConsumeAgentOutput(context.Background(), output)
	if err == nil || !strings.Contains(err.Error(), "stream_id=\"answer\"") {
		t.Fatalf("ConsumeAgentOutput() error = %v, want contextual Ogg error", err)
	}
}

func TestPeerAudioRouteAggregatorEmitsOneEpochForOverlappingRoutes(t *testing.T) {
	audio := newPeerAudioRouteAggregator()
	events := []*eventpb.PeerEvent{
		peerOutputAudioBoundary(eventpb.PeerEventType_PEER_EVENT_TYPE_BOS, "route-a", "assistant", "application/ogg; codecs=opus"),
		peerOutputAudioBoundary(eventpb.PeerEventType_PEER_EVENT_TYPE_BOS, "route-b", "effect", "audio/mpeg"),
		peerOutputAudioBoundary(eventpb.PeerEventType_PEER_EVENT_TYPE_EOS, "route-b", "effect", "audio/mpeg"),
		peerOutputAudioBoundary(eventpb.PeerEventType_PEER_EVENT_TYPE_EOS, "route-a", "assistant", "application/ogg; codecs=opus"),
	}
	var emitted []*eventpb.PeerEvent
	for _, event := range events {
		emit, err := audio.consume(event)
		if err != nil {
			t.Fatalf("consume(%s %s) error = %v", event.Type, event.StreamID(), err)
		}
		if emit {
			emitted = append(emitted, event)
		}
	}
	if err := audio.close(); err != nil {
		t.Fatalf("close() error = %v", err)
	}
	if len(emitted) != 2 {
		t.Fatalf("emitted events = %d, want 2", len(emitted))
	}
	if emitted[0].Type != eventpb.PeerEventType_PEER_EVENT_TYPE_BOS ||
		emitted[1].Type != eventpb.PeerEventType_PEER_EVENT_TYPE_EOS {
		t.Fatalf("emitted types = %s, %s", emitted[0].Type, emitted[1].Type)
	}
	for _, event := range emitted {
		if event.StreamID() != "route-a" || event.Label() != "assistant" {
			t.Fatalf("aggregate identity = %q/%q, want route-a/assistant", event.StreamID(), event.Label())
		}
		if event.StreamKindValue() != eventpb.StreamKind_STREAM_KIND_AUDIO {
			t.Fatalf("aggregate kind = %s, want AUDIO", event.StreamKindValue())
		}
		switch event.Type {
		case eventpb.PeerEventType_PEER_EVENT_TYPE_BOS:
			if event.GetBos().GetMimeType() != "" || event.GetBos().GetSequence() != 0 {
				t.Fatalf("BOS MIME/sequence = %q/%d, want empty/0", event.GetBos().GetMimeType(), event.GetBos().GetSequence())
			}
		case eventpb.PeerEventType_PEER_EVENT_TYPE_EOS:
			if event.GetEos().GetMimeType() != "" || event.GetEos().GetSequence() != 0 {
				t.Fatalf("EOS MIME/sequence = %q/%d, want empty/0", event.GetEos().GetMimeType(), event.GetEos().GetSequence())
			}
		}
	}
}

func TestPeerAudioRouteAggregatorStartsLaterEpoch(t *testing.T) {
	audio := newPeerAudioRouteAggregator()
	for _, streamID := range []string{"first", "second"} {
		for _, eventType := range []eventpb.PeerEventType{
			eventpb.PeerEventType_PEER_EVENT_TYPE_BOS,
			eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
		} {
			event := peerOutputAudioBoundary(eventType, streamID, "assistant", "audio/opus")
			emit, err := audio.consume(event)
			if err != nil || !emit {
				t.Fatalf("consume(%s %s) = %v, %v, want emit", eventType, streamID, emit, err)
			}
			if event.StreamID() != streamID {
				t.Fatalf("aggregate stream = %q, want %q", event.StreamID(), streamID)
			}
		}
	}
	if err := audio.close(); err != nil {
		t.Fatalf("close() error = %v", err)
	}
}

func TestPeerAudioRouteAggregatorMergesOverlappingAssistantRoutes(t *testing.T) {
	audio := newPeerAudioRouteAggregator()
	firstBOS := peerOutputAudioBoundary(
		eventpb.PeerEventType_PEER_EVENT_TYPE_BOS,
		"first",
		"assistant",
		"audio/opus",
	)
	secondBOS := peerOutputAudioBoundary(
		eventpb.PeerEventType_PEER_EVENT_TYPE_BOS,
		"second",
		"assistant",
		"audio/opus",
	)
	if emit, err := audio.consume(firstBOS); err != nil || !emit {
		t.Fatalf("consume(first BOS) = %v, %v, want emit", emit, err)
	}
	if emit, err := audio.consume(secondBOS); err != nil || emit {
		t.Fatalf("consume(second BOS) = %v, %v, want suppressed", emit, err)
	}
	if emit, err := audio.consume(peerOutputAudioBoundary(
		eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
		"first",
		"assistant",
		"audio/opus",
	)); err != nil || emit {
		t.Fatalf("consume(first EOS) = %v, %v, want suppressed", emit, err)
	}
	secondEOS := peerOutputAudioBoundary(
		eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
		"second",
		"assistant",
		"audio/opus",
	)
	if emit, err := audio.consume(secondEOS); err != nil || !emit {
		t.Fatalf("consume(second EOS) = %v, %v, want emit", emit, err)
	}
	if secondEOS.StreamID() != "first" {
		t.Fatalf("aggregate EOS stream = %q, want first", secondEOS.StreamID())
	}
	if err := audio.close(); err != nil {
		t.Fatalf("close() error = %v", err)
	}
}

func TestPeerAudioRouteAggregatorCutsEpochOnlyOnMixerCutover(t *testing.T) {
	audio := newPeerAudioRouteAggregator()
	firstBOS := peerOutputAudioBoundary(
		eventpb.PeerEventType_PEER_EVENT_TYPE_BOS,
		"first",
		"assistant",
		"audio/opus",
	)
	if emit, err := audio.consume(firstBOS); err != nil || !emit {
		t.Fatalf("consume(first BOS) = %v, %v, want emit", emit, err)
	}
	cutover := audio.cutover(&genx.MessageChunk{Ctrl: &genx.StreamCtrl{
		StreamID: "second", Label: "assistant", Timestamp: 1_000, BeginOfStream: true,
	}})
	if cutover == nil || cutover.Type != eventpb.PeerEventType_PEER_EVENT_TYPE_EOS ||
		cutover.StreamID() != "first" || cutover.StreamKindValue() != eventpb.StreamKind_STREAM_KIND_AUDIO ||
		cutover.GetEos().GetError() != nil {
		t.Fatalf("cutover event = %#v, want error-free audio EOS for first", cutover)
	}
	secondBOS := peerOutputAudioBoundary(
		eventpb.PeerEventType_PEER_EVENT_TYPE_BOS,
		"second",
		"assistant",
		"audio/opus",
	)
	if emit, err := audio.consume(secondBOS); err != nil || !emit {
		t.Fatalf("consume(second BOS) = %v, %v, want emit", emit, err)
	}
	if emit, err := audio.consume(peerOutputAudioBoundary(
		eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
		"first",
		"assistant",
		"audio/opus",
	)); err != nil || emit {
		t.Fatalf("consume(retired first EOS) = %v, %v, want ignored", emit, err)
	}
	secondEOS := peerOutputAudioBoundary(
		eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
		"second",
		"assistant",
		"audio/opus",
	)
	if emit, err := audio.consume(secondEOS); err != nil || !emit {
		t.Fatalf("consume(second EOS) = %v, %v, want emit", emit, err)
	}
	if err := audio.close(); err != nil {
		t.Fatalf("close() error = %v", err)
	}
}

func TestPeerAudioRouteAggregatorRouteEOSClosesOnlyMatchingAudio(t *testing.T) {
	aggregator := newPeerAudioRouteAggregator()
	for _, event := range []*eventpb.PeerEvent{
		peerOutputAudioBoundary(eventpb.PeerEventType_PEER_EVENT_TYPE_BOS, "route-a", "assistant", "audio/opus"),
		peerOutputAudioBoundary(eventpb.PeerEventType_PEER_EVENT_TYPE_BOS, "route-b", "effect", "audio/mpeg"),
	} {
		if _, err := aggregator.consume(event); err != nil {
			t.Fatalf("consume() error = %v", err)
		}
	}
	if event := aggregator.consumeRouteEOS(&genx.MessageChunk{
		Ctrl: &genx.StreamCtrl{StreamID: "route-a", EndOfStream: true, Error: "interrupted"},
	}); event != nil {
		t.Fatalf("first route EOS = %+v, want suppressed", event)
	}
	event := aggregator.consumeRouteEOS(&genx.MessageChunk{
		Ctrl: &genx.StreamCtrl{StreamID: "route-b", EndOfStream: true},
	})
	if event == nil || event.Type != eventpb.PeerEventType_PEER_EVENT_TYPE_EOS {
		t.Fatalf("final route EOS = %+v, want audio EOS", event)
	}
	if event.StreamKindValue() != eventpb.StreamKind_STREAM_KIND_AUDIO || event.StreamID() != "route-a" || event.Label() != "assistant" {
		t.Fatalf("final route EOS = %+v, want first route identity", event)
	}
	if event.GetEos().GetMimeType() != "" {
		t.Fatalf("final route EOS MIME = %q, want empty", event.GetEos().GetMimeType())
	}
	if err := aggregator.close(); err != nil {
		t.Fatalf("close() error = %v", err)
	}
}

func TestPeerAgentOutputPreservesNonAudioRouteEOS(t *testing.T) {
	var events bytes.Buffer
	broker := newPeerStreamEventBroker()
	unsubscribe, err := broker.Subscribe(&events)
	if err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	defer unsubscribe()
	tracks := &peerStreamFakeTracks{createdCh: make(chan struct{}, 1)}
	pcmChunk := func(streamID, label string) *genx.MessageChunk {
		return &genx.MessageChunk{
			Part: &genx.Blob{MIMEType: "audio/L16; rate=16000; channels=1", Data: []byte{0, 1}},
			Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: label, BeginOfStream: true},
		}
	}
	interrupt := func(streamID string) *genx.MessageChunk {
		return &genx.MessageChunk{
			Ctrl: &genx.StreamCtrl{StreamID: streamID, EndOfStream: true, Error: "interrupted"},
		}
	}
	output := &peerStreamSliceStream{chunks: []*genx.MessageChunk{
		pcmChunk("route-a", "assistant"),
		pcmChunk("route-b", "effect"),
		interrupt("route-a"),
		interrupt("route-b"),
	}, doneErr: genx.ErrDone}
	done := make(chan error, 1)
	go func() {
		done <- (peerAgentOutput{Events: broker, Tracks: tracks}).ConsumeAgentOutput(t.Context(), output)
	}()
	select {
	case <-tracks.createdCh:
	case <-time.After(time.Second):
		t.Fatal("audio track was not created")
	}
	if err := waitPeerAgentOutputDrain(t, tracks.mixer, done); err != nil {
		t.Fatalf("ConsumeAgentOutput() error = %v", err)
	}
	bos, err := readPeerStreamEvent(&events)
	if err != nil {
		t.Fatalf("read BOS error = %v", err)
	}
	eos, err := readPeerStreamEvent(&events)
	if err != nil {
		t.Fatalf("read EOS error = %v", err)
	}
	if bos.Type != eventpb.PeerEventType_PEER_EVENT_TYPE_BOS ||
		eos.Type != eventpb.PeerEventType_PEER_EVENT_TYPE_EOS ||
		bos.StreamID() != "route-a" || eos.StreamID() != "route-a" ||
		bos.StreamKindValue() != eventpb.StreamKind_STREAM_KIND_AUDIO ||
		eos.StreamKindValue() != eventpb.StreamKind_STREAM_KIND_UNSPECIFIED {
		t.Fatalf("aggregate boundaries = %#v, %#v", bos, eos)
	}
	audioEOS, err := readPeerStreamEvent(&events)
	if err != nil {
		t.Fatalf("read audio EOS error = %v", err)
	}
	lastRouteEOS, err := readPeerStreamEvent(&events)
	if err != nil {
		t.Fatalf("read last route EOS error = %v", err)
	}
	if audioEOS.Type != eventpb.PeerEventType_PEER_EVENT_TYPE_EOS ||
		audioEOS.StreamID() != "route-a" ||
		audioEOS.StreamKindValue() != eventpb.StreamKind_STREAM_KIND_AUDIO {
		t.Fatalf("audio EOS = %#v, want aggregate route-a audio EOS", audioEOS)
	}
	if lastRouteEOS.Type != eventpb.PeerEventType_PEER_EVENT_TYPE_EOS ||
		lastRouteEOS.StreamID() != "route-b" ||
		lastRouteEOS.StreamKindValue() != eventpb.StreamKind_STREAM_KIND_UNSPECIFIED {
		t.Fatalf("last route EOS = %#v, want route-b non-audio EOS", lastRouteEOS)
	}
	if _, err := readPeerStreamEvent(&events); !errors.Is(err, io.EOF) {
		t.Fatalf("trailing Event error = %v, want EOF", err)
	}
}

func TestPeerAgentOutputPreservesTextEOSForSharedAudioRoute(t *testing.T) {
	var events bytes.Buffer
	broker := newPeerStreamEventBroker()
	unsubscribe, err := broker.Subscribe(&events)
	if err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	defer unsubscribe()

	output := &peerStreamSliceStream{chunks: []*genx.MessageChunk{
		{
			Part: &genx.Blob{
				MIMEType: "audio/L16; rate=16000; channels=1",
				Data:     []byte{0, 1},
			},
			Ctrl: &genx.StreamCtrl{
				StreamID:      "answer",
				Label:         "assistant",
				BeginOfStream: true,
			},
		},
		{
			Part: genx.Text("hello"),
			Ctrl: &genx.StreamCtrl{StreamID: "answer", Label: "assistant"},
		},
		{
			Ctrl: &genx.StreamCtrl{
				StreamID:    "answer",
				Label:       "assistant",
				EndOfStream: true,
				Error:       "interrupted",
			},
		},
	}, doneErr: genx.ErrDone}
	tracks := &peerStreamFakeTracks{createdCh: make(chan struct{}, 1)}
	done := make(chan error, 1)
	go func() {
		done <- (peerAgentOutput{Events: broker, Tracks: tracks}).ConsumeAgentOutput(t.Context(), output)
	}()
	select {
	case <-tracks.createdCh:
	case <-time.After(time.Second):
		t.Fatal("audio track was not created")
	}
	if err := waitPeerAgentOutputDrain(t, tracks.mixer, done); err != nil {
		t.Fatalf("ConsumeAgentOutput() error = %v", err)
	}

	wantTypes := []eventpb.PeerEventType{
		eventpb.PeerEventType_PEER_EVENT_TYPE_BOS,
		eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DELTA,
		eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
		eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
	}
	for index, wantType := range wantTypes {
		event, err := readPeerStreamEvent(&events)
		if err != nil {
			t.Fatalf("read event %d error = %v", index, err)
		}
		if event.Type != wantType || event.StreamID() != "answer" {
			t.Fatalf("event %d = %#v, want %s for answer", index, event, wantType)
		}
		switch index {
		case 0, 2:
			if event.StreamKindValue() != eventpb.StreamKind_STREAM_KIND_AUDIO {
				t.Fatalf("event %d kind = %s, want AUDIO", index, event.StreamKindValue())
			}
		case 3:
			if event.StreamKindValue() != eventpb.StreamKind_STREAM_KIND_UNSPECIFIED {
				t.Fatalf("text route EOS kind = %s, want UNKNOWN", event.StreamKindValue())
			}
		}
	}
	if _, err := readPeerStreamEvent(&events); !errors.Is(err, io.EOF) {
		t.Fatalf("trailing Event error = %v, want EOF", err)
	}
}

func TestPeerStreamEventsPreserveErroredTextTerminal(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		text genx.Text
		want []eventpb.PeerEventType
	}{
		{name: "empty", want: []eventpb.PeerEventType{eventpb.PeerEventType_PEER_EVENT_TYPE_EOS}},
		{name: "final text", text: "tail", want: []eventpb.PeerEventType{
			eventpb.PeerEventType_PEER_EVENT_TYPE_TEXT_DELTA,
			eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			events := peerStreamEventsFromChunk(&genx.MessageChunk{
				Role: genx.RoleModel, Part: test.text,
				Ctrl: &genx.StreamCtrl{
					StreamID: "answer", Label: "assistant", EndOfStream: true,
					Error: "provider failed", ErrorCode: "MODEL_ERROR",
				},
			})
			if len(events) != len(test.want) {
				t.Fatalf("events = %#v, want types %v", events, test.want)
			}
			for index, wantType := range test.want {
				if events[index].Type != wantType || events[index].StreamID() != "answer" || events[index].Label() != "assistant" {
					t.Fatalf("event %d = %#v, want %s for answer/assistant", index, events[index], wantType)
				}
			}
			terminal := events[len(events)-1]
			if terminal.StreamKindValue() != eventpb.StreamKind_STREAM_KIND_TEXT ||
				terminal.GetEos().GetMimeType() != "" ||
				terminal.GetEos().GetError().GetMessage() != "provider failed" ||
				terminal.GetEos().GetError().GetCode() != "MODEL_ERROR" {
				t.Fatalf("terminal kind=%s MIME=%q error=%#v", terminal.StreamKindValue(), terminal.GetEos().GetMimeType(), terminal.GetEos().GetError())
			}
			if test.text != "" && events[0].Text() != string(test.text) {
				t.Fatalf("text delta = %q, want %q", events[0].Text(), test.text)
			}
		})
	}
}

func TestPeerStreamEventsEndInterruptedRepliesWithoutError(t *testing.T) {
	for _, ctrl := range []genx.StreamCtrl{
		{Error: "interrupted"},
		{Error: context.Canceled.Error()},
		{ErrorCode: "STREAM_INTERRUPTED"},
	} {
		ctrl.StreamID = "old-reply"
		ctrl.Label = "assistant"
		ctrl.EndOfStream = true
		events := peerStreamEventsFromChunk(&genx.MessageChunk{Role: genx.RoleModel, Part: genx.Text(""), Ctrl: &ctrl})
		if len(events) != 1 || events[0].Type != eventpb.PeerEventType_PEER_EVENT_TYPE_EOS || events[0].StreamID() != "old-reply" || events[0].StreamError() != nil {
			t.Fatalf("normal interruption %+v produced events %+v", ctrl, events)
		}
	}
}

func TestPeerAgentOutputCancellationEndsAudioWithoutError(t *testing.T) {
	var events bytes.Buffer
	broker := newPeerStreamEventBroker()
	unsubscribe, err := broker.Subscribe(&events)
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	output := &peerStreamSliceStream{chunks: []*genx.MessageChunk{{
		Part: &genx.Blob{MIMEType: "audio/opus"},
		Ctrl: &genx.StreamCtrl{StreamID: "old-reply", Label: "assistant", BeginOfStream: true},
	}}, doneErr: context.Canceled}
	if err := (peerAgentOutput{Events: broker}).ConsumeAgentOutput(t.Context(), output); !errors.Is(err, context.Canceled) {
		t.Fatalf("consumer error = %v, want cancellation preserved internally", err)
	}
	for _, eventType := range []eventpb.PeerEventType{eventpb.PeerEventType_PEER_EVENT_TYPE_BOS, eventpb.PeerEventType_PEER_EVENT_TYPE_EOS} {
		event, err := readPeerStreamEvent(&events)
		if err != nil || event.Type != eventType || event.StreamID() != "old-reply" || event.StreamError() != nil {
			t.Fatalf("audio boundary = %+v, err=%v", event, err)
		}
	}
	if _, err := readPeerStreamEvent(&events); !errors.Is(err, io.EOF) {
		t.Fatalf("extra terminal event: %v", err)
	}
}

func TestPeerAudioRouteAggregatorRejectsMalformedLifecycle(t *testing.T) {
	tests := []struct {
		name   string
		events []*eventpb.PeerEvent
		close  bool
	}{
		{
			name: "duplicate BOS",
			events: []*eventpb.PeerEvent{
				peerOutputAudioBoundary(eventpb.PeerEventType_PEER_EVENT_TYPE_BOS, "route", "assistant", "audio/opus"),
				peerOutputAudioBoundary(eventpb.PeerEventType_PEER_EVENT_TYPE_BOS, "route", "assistant", "audio/opus"),
			},
		},
		{
			name: "unmatched EOS",
			events: []*eventpb.PeerEvent{
				peerOutputAudioBoundary(eventpb.PeerEventType_PEER_EVENT_TYPE_EOS, "route", "assistant", "audio/opus"),
			},
		},
		{
			name: "empty stream",
			events: []*eventpb.PeerEvent{
				peerOutputAudioBoundary(eventpb.PeerEventType_PEER_EVENT_TYPE_BOS, "", "assistant", "audio/opus"),
			},
		},
		{
			name: "open route at termination",
			events: []*eventpb.PeerEvent{
				peerOutputAudioBoundary(eventpb.PeerEventType_PEER_EVENT_TYPE_BOS, "route", "assistant", "audio/opus"),
			},
			close: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			audio := newPeerAudioRouteAggregator()
			var gotErr error
			for _, event := range tt.events {
				_, gotErr = audio.consume(event)
				if gotErr != nil {
					break
				}
			}
			if gotErr == nil && tt.close {
				gotErr = audio.close()
			}
			if gotErr == nil {
				t.Fatal("malformed lifecycle was accepted")
			}
		})
	}
}

func TestPeerAgentOutputClosesAggregateAudioEpochOnMalformedLifecycle(t *testing.T) {
	var events bytes.Buffer
	broker := newPeerStreamEventBroker()
	unsubscribe, err := broker.Subscribe(&events)
	if err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	defer unsubscribe()
	output := &peerStreamSliceStream{chunks: []*genx.MessageChunk{{
		Part: &genx.Blob{MIMEType: "audio/opus"},
		Ctrl: &genx.StreamCtrl{StreamID: "route-a", Label: "assistant", BeginOfStream: true},
	}}, doneErr: genx.ErrDone}
	err = (peerAgentOutput{Events: broker}).ConsumeAgentOutput(t.Context(), output)
	if err == nil || !strings.Contains(err.Error(), "open audio route") {
		t.Fatalf("ConsumeAgentOutput() error = %v, want open route", err)
	}
	bos, err := readPeerStreamEvent(&events)
	if err != nil {
		t.Fatalf("read BOS error = %v", err)
	}
	eos, err := readPeerStreamEvent(&events)
	if err != nil {
		t.Fatalf("read EOS error = %v", err)
	}
	if bos.Type != eventpb.PeerEventType_PEER_EVENT_TYPE_BOS ||
		eos.Type != eventpb.PeerEventType_PEER_EVENT_TYPE_EOS ||
		bos.StreamID() != "route-a" || eos.StreamID() != "route-a" ||
		eos.StreamKindValue() != eventpb.StreamKind_STREAM_KIND_AUDIO ||
		eos.GetEos().GetMimeType() != "" ||
		eos.GetEos().GetError().GetCode() != "AGENT_AUDIO_OUTPUT_ERROR" {
		t.Fatalf("aggregate boundaries = %#v, %#v", bos, eos)
	}
}

func TestPeerAgentOutputPreservesProviderFailureOnSyntheticAudioEOS(t *testing.T) {
	providerErr := errors.New("doubaospeech: quota exceeded for types: concurrency (code=45000292, reqid=request-a, trace_id=, log_id=log-a, connect_id=, http_status=0)")
	var events bytes.Buffer
	broker := newPeerStreamEventBroker()
	unsubscribe, err := broker.Subscribe(&events)
	if err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	defer unsubscribe()
	output := &peerStreamSliceStream{chunks: []*genx.MessageChunk{{
		Part: &genx.Blob{MIMEType: "audio/opus"},
		Ctrl: &genx.StreamCtrl{StreamID: "route-a", Label: "assistant", BeginOfStream: true},
	}}, doneErr: providerErr}
	err = (peerAgentOutput{Events: broker}).ConsumeAgentOutput(t.Context(), output)
	if !errors.Is(err, providerErr) {
		t.Fatalf("ConsumeAgentOutput() error = %v, want provider error", err)
	}
	if _, err := readPeerStreamEvent(&events); err != nil {
		t.Fatalf("read BOS error = %v", err)
	}
	eos, err := readPeerStreamEvent(&events)
	if err != nil {
		t.Fatalf("read EOS error = %v", err)
	}
	if got := eos.GetEos().GetError().GetMessage(); got != providerErr.Error() {
		t.Fatalf("synthetic audio EOS error = %q, want %q", got, providerErr)
	}
}

func peerOutputAudioBoundary(eventType eventpb.PeerEventType, streamID, label, mimeType string) *eventpb.PeerEvent {
	if eventType == eventpb.PeerEventType_PEER_EVENT_TYPE_BOS {
		return &eventpb.PeerEvent{
			Version: eventpb.Version,
			Type:    eventType,
			Payload: &eventpb.PeerEvent_Bos{Bos: &eventpb.StreamBegin{
				StreamId: streamID, Kind: eventpb.StreamKind_STREAM_KIND_AUDIO,
				Label: label, MimeType: mimeType, Sequence: 41,
			}},
		}
	}
	return &eventpb.PeerEvent{
		Version: eventpb.Version,
		Type:    eventType,
		Payload: &eventpb.PeerEvent_Eos{Eos: &eventpb.StreamEnd{
			StreamId: streamID, Kind: eventpb.StreamKind_STREAM_KIND_AUDIO,
			Label: label, MimeType: mimeType, Sequence: 42,
		}},
	}
}

func TestPeerAgentOutputReusesPCMTrack(t *testing.T) {
	tracks := &peerStreamFakeTracks{createdCh: make(chan struct{}, 1)}
	output := &peerStreamSliceStream{chunks: []*genx.MessageChunk{
		{Part: &genx.Blob{MIMEType: "audio/L16; rate=16000; channels=1", Data: []byte{0, 1}}},
		{Part: &genx.Blob{MIMEType: "audio/L16; rate=16000; channels=1", Data: []byte{0, 2}}},
	}, doneErr: genx.ErrDone}
	done := make(chan error, 1)
	go func() {
		done <- (peerAgentOutput{Tracks: tracks}).ConsumeAgentOutput(context.Background(), output)
	}()
	<-tracks.createdCh
	if err := waitPeerAgentOutputDrain(t, tracks.mixer, done); err != nil {
		t.Fatalf("ConsumeAgentOutput() error = %v", err)
	}
	if tracks.created != 1 {
		t.Fatalf("audio tracks created = %d, want 1", tracks.created)
	}
	if len(tracks.track.chunks) != 2 {
		t.Fatalf("track chunks = %d, want 2", len(tracks.track.chunks))
	}
}

type peerStreamSliceStream struct {
	chunks  []*genx.MessageChunk
	doneErr error
}

func (s *peerStreamSliceStream) Next() (*genx.MessageChunk, error) {
	if len(s.chunks) == 0 {
		if s.doneErr != nil {
			return nil, s.doneErr
		}
		return nil, io.EOF
	}
	chunk := s.chunks[0]
	s.chunks = s.chunks[1:]
	return chunk, nil
}

func (*peerStreamSliceStream) Close() error {
	return nil
}

func (*peerStreamSliceStream) CloseWithError(error) error {
	return nil
}

type peerStreamFakeTracks struct {
	created   int
	createdCh chan struct{}
	track     *peerStreamFakeTrack
	mixer     *pcm.Mixer
}

func (t *peerStreamFakeTracks) CreateAudioTrack(...pcm.TrackOption) (pcm.Track, *pcm.TrackCtrl, error) {
	t.created++
	t.track = &peerStreamFakeTrack{}
	if t.mixer == nil {
		t.mixer = pcm.NewMixer(pcm.L16Mono16K)
	}
	_, ctrl, err := t.mixer.CreateTrack()
	if t.createdCh != nil {
		select {
		case t.createdCh <- struct{}{}:
		default:
		}
	}
	return t.track, ctrl, err
}

func waitPeerAgentOutputDrain(t *testing.T, mixer *pcm.Mixer, done <-chan error) error {
	t.Helper()
	buffer := make([]byte, mixer.Output().BytesInDuration(60*time.Millisecond))
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			if _, err := mixer.Read(buffer); err != nil {
				return
			}
		}
	}()
	select {
	case err := <-done:
		_ = mixer.Close()
		<-readDone
		return err
	case <-time.After(time.Second):
		_ = mixer.Close()
		<-readDone
		t.Fatal("audio output did not finish after mixer drain")
		return nil
	}
}

type peerStreamFakeTrack struct {
	chunks []pcm.Chunk
}

func (t *peerStreamFakeTrack) Write(chunk pcm.Chunk) error {
	t.chunks = append(t.chunks, chunk)
	return nil
}

// TestPeerAgentOutputPassthroughReachesDeviceWithoutDecoder pins the SFU
// zero-decode downlink: a passthrough route writes each raw Opus payload to
// the device packet writer, never creates a decoder or mixer track, and still
// brackets the route with audio BOS/EOS Peer Events.
func TestPeerAgentOutputPassthroughReachesDeviceWithoutDecoder(t *testing.T) {
	var events bytes.Buffer
	broker := newPeerStreamEventBroker()
	unsubscribe, err := broker.Subscribe(&events)
	if err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	defer unsubscribe()
	tracks := &peerStreamFakeTracks{}
	// Deliberately not a decodable Opus packet: a decoder would reject it,
	// so reaching the device unchanged proves nothing decoded it.
	packets := [][]byte{{0x78, 0xAA, 0xBB}, {0x78, 0xCC}}
	var written [][]byte
	output := &peerStreamSliceStream{chunks: []*genx.MessageChunk{
		{Name: "peer-b", Part: &genx.Blob{MIMEType: agenthost.OpusPassthroughMIME}, Ctrl: &genx.StreamCtrl{StreamID: "sfu/peer-b/1", Label: "peer-b", BeginOfStream: true}},
		{Name: "peer-b", Part: &genx.Blob{MIMEType: agenthost.OpusPassthroughMIME, Data: packets[0]}, Ctrl: &genx.StreamCtrl{StreamID: "sfu/peer-b/1", Label: "peer-b"}},
		{Name: "peer-b", Part: &genx.Blob{MIMEType: agenthost.OpusPassthroughMIME, Data: packets[1]}, Ctrl: &genx.StreamCtrl{StreamID: "sfu/peer-b/1", Label: "peer-b"}},
		{Name: "peer-b", Part: &genx.Blob{MIMEType: agenthost.OpusPassthroughMIME}, Ctrl: &genx.StreamCtrl{StreamID: "sfu/peer-b/1", Label: "peer-b", EndOfStream: true}},
	}, doneErr: genx.ErrDone}
	err = (peerAgentOutput{
		Events: broker,
		Tracks: tracks,
		Packets: func(_ context.Context, packet []byte, _ *packet.OpusTiming, _ string) error {
			written = append(written, append([]byte(nil), packet...))
			return nil
		},
	}).ConsumeAgentOutput(t.Context(), output)
	if err != nil {
		t.Fatalf("ConsumeAgentOutput() error = %v", err)
	}
	if tracks.created != 0 {
		t.Fatalf("passthrough created %d mixer tracks, want 0", tracks.created)
	}
	if len(written) != 2 || !bytes.Equal(written[0], packets[0]) || !bytes.Equal(written[1], packets[1]) {
		t.Fatalf("device packets = %x, want %x", written, packets)
	}
	bos, err := readPeerStreamEvent(&events)
	if err != nil {
		t.Fatalf("read BOS: %v", err)
	}
	eos, err := readPeerStreamEvent(&events)
	if err != nil {
		t.Fatalf("read EOS: %v", err)
	}
	if bos.Type != eventpb.PeerEventType_PEER_EVENT_TYPE_BOS || bos.StreamKindValue() != eventpb.StreamKind_STREAM_KIND_AUDIO ||
		bos.StreamID() != "sfu/peer-b/1" || bos.Label() != "peer-b" || bos.GetBos().GetMimeType() != "" {
		t.Fatalf("BOS event = %+v", bos)
	}
	if eos.Type != eventpb.PeerEventType_PEER_EVENT_TYPE_EOS || eos.StreamID() != "sfu/peer-b/1" || eos.StreamError() != nil {
		t.Fatalf("EOS event = %+v", eos)
	}
	if _, err := readPeerStreamEvent(&events); err == nil {
		t.Fatal("passthrough emitted more than BOS and EOS events")
	}
}

func TestPeerAgentOutputPassthroughRequiresPacketWriter(t *testing.T) {
	tracks := &peerStreamFakeTracks{}
	output := &peerStreamSliceStream{chunks: []*genx.MessageChunk{
		{Part: &genx.Blob{MIMEType: agenthost.OpusPassthroughMIME, Data: []byte{0x78, 0x01}}, Ctrl: &genx.StreamCtrl{StreamID: "sfu/peer-b/1", Label: "peer-b", BeginOfStream: true}},
	}, doneErr: genx.ErrDone}
	err := (peerAgentOutput{Events: newPeerStreamEventBroker(), Tracks: tracks}).ConsumeAgentOutput(t.Context(), output)
	if err == nil || !strings.Contains(err.Error(), "passthrough") {
		t.Fatalf("ConsumeAgentOutput() error = %v, want passthrough rejection", err)
	}
	if tracks.created != 0 {
		t.Fatalf("rejected passthrough created %d mixer tracks", tracks.created)
	}
}

func TestQuotaTerminalEventHasSafeCorrelatedError(t *testing.T) {
	for _, cause := range []error{peerquota.ErrDenied, peerquota.ErrUnavailable} {
		chunk := genx.NewTextEndOfStream()
		chunk.Ctrl.StreamID = "affected-response"
		genx.SetStreamError(chunk.Ctrl, cause)
		events := peerStreamEventsFromChunk(chunk)
		if len(events) != 1 || events[0].GetEos() == nil {
			t.Fatalf("events = %+v", events)
		}
		end := events[0].GetEos()
		code, message, retryable, _ := peerquota.ErrorDetails(cause)
		if end.StreamId != "affected-response" || end.Error == nil || end.Error.Code != code || end.Error.Message != message || end.Error.Retryable != retryable {
			t.Fatalf("EOS = %+v", end)
		}
	}
}

func TestPeerAgentOutputQuotaFailureEndsActiveAudioWithSafeDetails(t *testing.T) {
	for _, cause := range []error{peerquota.ErrDenied, peerquota.ErrUnavailable, peerquota.ErrClosed, errors.Join(context.Canceled, peerquota.ErrDenied), errors.Join(context.Canceled, peerquota.ErrUnavailable)} {
		t.Run(cause.Error(), func(t *testing.T) {
			var events bytes.Buffer
			broker := newPeerStreamEventBroker()
			unsubscribe, err := broker.Subscribe(&events)
			if err != nil {
				t.Fatal(err)
			}
			defer unsubscribe()
			output := &peerStreamSliceStream{chunks: []*genx.MessageChunk{{Part: &genx.Blob{MIMEType: "audio/opus"}, Ctrl: &genx.StreamCtrl{StreamID: "affected-audio", Label: "assistant", BeginOfStream: true}}}, doneErr: fmt.Errorf("private endpoint details: %w", cause)}
			if err := (peerAgentOutput{Events: broker}).ConsumeAgentOutput(t.Context(), output); !errors.Is(err, cause) {
				t.Fatalf("consumer error=%v", err)
			}
			if _, err := readPeerStreamEvent(&events); err != nil {
				t.Fatal(err)
			}
			eos, err := readPeerStreamEvent(&events)
			if err != nil {
				t.Fatal(err)
			}
			code, message, retryable, _ := peerquota.ErrorDetails(cause)
			failure := eos.GetEos().GetError()
			if eos.StreamID() != "affected-audio" || failure.GetCode() != code || failure.GetMessage() != message || failure.GetRetryable() != retryable {
				t.Fatalf("audio EOS=%+v", eos)
			}
		})
	}
}

func TestPeerStreamEventToChunkMarksWireCancellationAsExpectedTerminal(t *testing.T) {
	tests := []struct {
		name         string
		code         string
		message      string
		wantExpected bool
		wantMessage  string
	}{
		{name: "coded CANCELED", code: "CANCELED", message: "canceled", wantExpected: true, wantMessage: "canceled"},
		{name: "coded STREAM_CANCELED without message", code: "STREAM_CANCELED", wantExpected: true, wantMessage: "STREAM_CANCELED"},
		{name: "uncoded canceled", message: "canceled", wantExpected: true, wantMessage: "canceled"},
		{name: "uncoded cancelled", message: "cancelled", wantExpected: true, wantMessage: "cancelled"},
		{name: "uncoded context canceled", message: context.Canceled.Error(), wantExpected: true, wantMessage: context.Canceled.Error()},
		{name: "non-cancel code with canceled text", code: "PROVIDER_ERROR", message: "canceled", wantExpected: false, wantMessage: "canceled"},
		{name: "other code", code: "MIME_CHANGED", message: "mime changed", wantExpected: false, wantMessage: "mime changed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			chunk, err := peerStreamEventToChunk(&eventpb.PeerEvent{
				Version: eventpb.Version,
				Type:    eventpb.PeerEventType_PEER_EVENT_TYPE_EOS,
				Payload: &eventpb.PeerEvent_Eos{Eos: &eventpb.StreamEnd{
					StreamId: "turn-1",
					Error:    &eventpb.EventError{Code: tc.code, Message: tc.message},
				}},
			})
			if err != nil {
				t.Fatalf("peerStreamEventToChunk() error = %v", err)
			}
			wrapped := fmt.Errorf("eino: input text Stream failed: %w", genx.StreamError(chunk.Ctrl))
			if got := genx.StreamError(chunk.Ctrl).Error(); got != tc.wantMessage {
				t.Fatalf("StreamError() = %q, want %q", got, tc.wantMessage)
			}
			if errors.Is(wrapped, context.Canceled) {
				t.Fatalf("wire EOS unexpectedly matched context.Canceled: %v", wrapped)
			}
			expected, ok := errors.AsType[agenthost.ExpectedTerminalError](wrapped)
			if got := ok && expected.ExpectedTerminal(); got != tc.wantExpected {
				t.Fatalf("ExpectedTerminal = %v, want %v", got, tc.wantExpected)
			}
		})
	}
}

func TestSFURevokedImplementsExpectedTerminalError(t *testing.T) {
	if sfu.ErrRevoked.Error() != "sfu: workspace access revoked" {
		t.Fatalf("ErrRevoked = %q", sfu.ErrRevoked.Error())
	}
	wrapped := fmt.Errorf("consumer: %w", sfu.ErrRevoked)
	if !errors.Is(wrapped, sfu.ErrRevoked) {
		t.Fatal("wrapped ErrRevoked did not match errors.Is")
	}
	expected, ok := errors.AsType[agenthost.ExpectedTerminalError](wrapped)
	if !ok || !expected.ExpectedTerminal() {
		t.Fatalf("ErrRevoked did not report ExpectedTerminal: ok=%v", ok)
	}
}

type publicCancelError struct{ cause error }

func (e publicCancelError) Error() string { return "quota canceled" }
func (e publicCancelError) Unwrap() error { return e.cause }
func (e publicCancelError) PublicError() (string, string, bool) {
	return "QUOTA_EXHAUSTED", "quota exhausted", false
}

func TestLogTerminalRouteErrorDowngradesExpectedTerminalCause(t *testing.T) {
	tests := []struct {
		name      string
		cause     error
		wantLevel slog.Level
	}{
		{
			name:      "wrapped wire cancel",
			cause:     fmt.Errorf("eino: input text Stream failed: %w", peerStreamExpectedCancelError{message: "canceled"}),
			wantLevel: slog.LevelWarn,
		},
		{
			name:      "wrapped context canceled",
			cause:     fmt.Errorf("eino: input text Stream failed: %w", context.Canceled),
			wantLevel: slog.LevelWarn,
		},
		{
			name:      "public error wrapping cancel stays error",
			cause:     publicCancelError{cause: context.Canceled},
			wantLevel: slog.LevelError,
		},
		{
			name:      "unexpected provider error",
			cause:     errors.New("provider failure"),
			wantLevel: slog.LevelError,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			capture := captureSlog(t)
			output := peerAgentOutput{
				Logger:        slog.Default(),
				PeerPublicKey: "peer-1",
				WorkspaceName: func(context.Context) string { return "ws-1" },
			}
			chunk := &genx.MessageChunk{
				Role: genx.RoleModel,
				Part: genx.Text(""),
				Ctrl: &genx.StreamCtrl{
					StreamID:    "stream-1",
					Label:       "assistant",
					EndOfStream: true,
				},
			}
			genx.SetStreamError(chunk.Ctrl, tc.cause)
			output.logTerminalRouteError(t.Context(), chunk, make(map[string]struct{}))
			record, attrs := onlyCapturedRecord(t, capture)
			if record.Level != tc.wantLevel || record.Message != "gizclaw: assistant route failed" {
				t.Fatalf("record = (%v, %q, %#v), want level %v", record.Level, record.Message, attrs, tc.wantLevel)
			}
		})
	}
}

func TestPermissionFailureLogLevel(t *testing.T) {
	if got := permissionFailureLogLevel(context.Canceled); got != slog.LevelDebug {
		t.Fatalf("canceled level = %v, want DEBUG", got)
	}
	if got := permissionFailureLogLevel(fmt.Errorf("wrapped: %w", context.Canceled)); got != slog.LevelDebug {
		t.Fatalf("wrapped canceled level = %v, want DEBUG", got)
	}
	if got := permissionFailureLogLevel(context.DeadlineExceeded); got != slog.LevelWarn {
		t.Fatalf("timeout level = %v, want WARN", got)
	}
	if got := permissionFailureLogLevel(errors.New("store error")); got != slog.LevelWarn {
		t.Fatalf("store error level = %v, want WARN", got)
	}
}
