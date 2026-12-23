package giztestcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/audio/codecconv"
	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	"github.com/GizClaw/gizclaw-go/pkgs/giztest"
)

func testOggOpus(t *testing.T) ([]byte, [][]byte) {
	t.Helper()
	packets, err := appendRealtimeTailSilence(nil, 40*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	var audio bytes.Buffer
	if err := codecconv.OpusPacketsToOgg(&audio, 16000, 1, packets); err != nil {
		t.Fatal(err)
	}
	return audio.Bytes(), packets
}

func TestReadPeerStreamTimestampsBeforeObservation(t *testing.T) {
	stream := newFakeRelayStream()
	defer func() { _ = stream.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	observingFirst := make(chan struct{})
	var once sync.Once
	next := readPeerStreamObserved(ctx, stream, func(*genx.MessageChunk, time.Time, peerAudioClass) {
		once.Do(func() {
			close(observingFirst)
			time.Sleep(200 * time.Millisecond)
		})
	})
	stream.in <- &genx.MessageChunk{Part: genx.Text("first")}
	select {
	case <-observingFirst:
	case <-ctx.Done():
		t.Fatal("first chunk was not observed")
	}
	time.Sleep(20 * time.Millisecond)
	stream.in <- &genx.MessageChunk{Part: genx.Text("second")}
	var first, second nextPeerStreamResult
	select {
	case first = <-next:
	case <-ctx.Done():
		t.Fatal("first chunk was not delivered")
	}
	select {
	case second = <-next:
	case <-ctx.Done():
		t.Fatal("second chunk was not delivered")
	}
	if got := second.receivedAt.Sub(first.receivedAt); got >= 100*time.Millisecond {
		t.Fatalf("read gap = %s, want less than 100ms despite slow observation", got)
	}
}

func TestAudioInputChunksKeepRealtimeOpen(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		wantEOS bool
	}{
		{mode: "push-to-talk", wantEOS: true},
		{mode: "realtime", wantEOS: false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			chunks := audioInputChunks(tc.mode, "turn", "audio/opus", [][]byte{{1, 2, 3}})
			audioBOS := 0
			if tc.mode == "push-to-talk" {
				audioBOS = 1
				if chunks[0].Part != nil || !chunks[0].IsBeginOfStream() || chunks[len(chunks)-1].Part != nil {
					t.Fatal("PTT must wrap its audio channel in control BOS/EOS")
				}
			}
			wantMode := tc.mode
			if tc.mode == "push-to-talk" {
				wantMode = ""
			}
			if got := chunks[audioBOS].Ctrl.InputMode; got != wantMode {
				t.Fatalf("audio BOS input mode = %q, want %q", got, wantMode)
			}
			last := chunks[len(chunks)-1]
			if got := last.IsEndOfStream(); got != tc.wantEOS {
				t.Fatalf("last chunk EndOfStream = %t, want %t", got, tc.wantEOS)
			}
		})
	}
}

func TestAudioInputChunksMatchDevicePTTBoundaries(t *testing.T) {
	for _, packets := range [][][]byte{nil, {{1, 2}, {3, 4}}} {
		chunks := audioInputChunks("push-to-talk", "held-input", "audio/opus", packets)
		var boundaries []string
		var sent [][]byte
		for _, chunk := range chunks {
			if chunk.Ctrl.StreamID != "held-input" || chunk.Ctrl.Label != "user" {
				t.Fatal("one PTT gesture changed its stream or label")
			}
			kind := "control"
			if blob, ok := chunk.Part.(*genx.Blob); ok {
				kind = "audio"
				if len(blob.Data) > 0 {
					sent = append(sent, blob.Data)
				}
			}
			if chunk.IsBeginOfStream() {
				boundaries = append(boundaries, kind+" BOS")
			}
			if chunk.IsEndOfStream() {
				boundaries = append(boundaries, kind+" EOS")
			}
		}
		want := []string{"control BOS", "control EOS"}
		if len(packets) > 0 {
			want = []string{"control BOS", "audio BOS", "audio EOS", "control EOS"}
		}
		if !slices.Equal(boundaries, want) || !slices.EqualFunc(sent, packets, bytes.Equal) {
			t.Fatalf("PTT boundaries = %v, packets = %v; want %v and unchanged packets", boundaries, sent, want)
		}
	}
}

func TestPeerStreamDefaultPTTHoldGate(t *testing.T) {
	stream := &pttGateStream{fakeRelayStream: newFakeRelayStream()}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	audio, _ := testOggOpus(t)
	_, err := invokePeerStream(ctx, nil, func() (peerStream, error) { return stream, nil }, giztest.Step{
		PeerStream: &giztest.PeerStreamOperation{Mode: "push-to-talk", Completion: "input_sent"},
	}, audio, 0)
	if err != nil {
		t.Fatal(err)
	}
	control := nextPush(t, stream.fakeRelayStream)
	if control.Part != nil || !control.IsBeginOfStream() {
		t.Fatal("press did not send a control BOS")
	}
	begin := nextPush(t, stream.fakeRelayStream)
	if !begin.IsBeginOfStream() || begin.Part == nil || begin.Ctrl.InputMode != "" {
		t.Fatalf("Main hold gate or workspace-owned input mode was lost: %+v", begin)
	}
	// Measure the sender's boundary timestamps, independent of when the test
	// goroutine is scheduled to read them. Allow only a small call overhead.
	if held := stream.audioBOS.Sub(stream.controlBOS); held < pushToTalkHoldThreshold-10*time.Millisecond {
		t.Fatalf("audio channel opened after %v, want the 500ms hold threshold", held)
	}
}

type pttGateStream struct {
	*fakeRelayStream
	controlBOS time.Time
	audioBOS   time.Time
}

func (s *pttGateStream) Push(ctx context.Context, chunk *genx.MessageChunk) error {
	if chunk.IsBeginOfStream() {
		if chunk.Part == nil {
			s.controlBOS = time.Now()
		} else {
			s.audioBOS = time.Now()
		}
	}
	return s.fakeRelayStream.Push(ctx, chunk)
}

func TestEinoPTTRegressionDocuments(t *testing.T) {
	for _, scenario := range []string{"long-input", "short-history"} {
		_, err := giztest.LoadDocument("../../../../tests/gizclaw-e2e/giztest/eino-voice-assistant.push-to-talk-"+scenario+".giztest.yaml", newDriver(false, nil))
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestPeerStreamTerminalErrorIsNotInterruption(t *testing.T) {
	chunk := &genx.MessageChunk{Ctrl: &genx.StreamCtrl{Error: "provider quota exceeded"}}
	if got := peerStreamTerminalError(chunk); got != "provider quota exceeded" {
		t.Fatalf("terminal error classification = %q", got)
	}
	chunk.Ctrl.ErrorCode = "PROVIDER_QUOTA_EXCEEDED"
	if got := peerStreamTerminalError(chunk); got != "PROVIDER_QUOTA_EXCEEDED: provider quota exceeded" {
		t.Fatalf("terminal error with code = %q", got)
	}
	chunk.Ctrl.Error = "interrupted"
	if got := peerStreamTerminalError(chunk); got != "" {
		t.Fatalf("interruption classified as terminal error %q", got)
	}
}

func TestPeerStreamAudioCaptureMaxBytes(t *testing.T) {
	vars := mustVariables(t, map[string]giztest.VariableSpec{
		"audio": {Direction: "output", Type: "audio", MaxBytes: 4096},
	})
	for _, tc := range []struct {
		name string
		step giztest.Step
		want int
	}{
		{name: "streamed without buffering", step: giztest.Step{}, want: 0},
		{name: "explicit audio capture", step: giztest.Step{Capture: map[string]string{"audio": "/audio"}}, want: 4096},
		{name: "unrelated capture", step: giztest.Step{Capture: map[string]string{"audio": "/text"}}, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := peerStreamAudioCaptureMaxBytes(tc.step, vars)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("capture max bytes = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestDecodeOpusPacketsRejectsEmptyInput(t *testing.T) {
	if _, err := decodeOpusPackets(nil); err == nil {
		t.Fatal("empty Opus input accepted")
	}
}

func TestDecodeOpusPacketsCopiesRawPacket(t *testing.T) {
	input := []byte{1, 2, 3}
	packets, err := decodeOpusPackets(input)
	if err != nil {
		t.Fatal(err)
	}
	input[0] = 9
	if packets[0][0] != 1 {
		t.Fatal("packet aliases caller input")
	}
}

func TestPeerAudioPacingSummarizesPacketClockAndArrivalGaps(t *testing.T) {
	var pacing peerAudioPacing
	packet := []byte{0xf8}
	started := time.Unix(1, 0)
	for _, offset := range []time.Duration{0, 20 * time.Millisecond, 41 * time.Millisecond, 60 * time.Millisecond} {
		pacing.observe(started.Add(offset), [][]byte{packet})
	}
	summary := pacing.summary()
	if summary["packets"] != 4 || summary["audio_ms"] != int64(80) || summary["target_span_ms"] != int64(60) || summary["receive_span_ms"] != int64(60) {
		t.Fatalf("pacing summary = %#v", summary)
	}
	if summary["mean_packet_ms"] != float64(20) || summary["mean_interval_ms"] != float64(20) || summary["p95_interval_ms"] != float64(21) || summary["max_interval_ms"] != float64(21) || summary["absolute_drift_ms"] != float64(0) {
		t.Fatalf("pacing intervals = %#v", summary)
	}
	if summary["max_interval_after_packet"] != 2 || summary["max_interval_start_ms"] != float64(20) {
		t.Fatalf("maximum interval location = %#v", summary)
	}
	if summary["max_interval_started_at"] != "1970-01-01T00:00:01.02Z" {
		t.Fatalf("maximum interval timestamp = %v", summary["max_interval_started_at"])
	}
}

func TestPeerAudioPacingOmitsUnavailableIntervals(t *testing.T) {
	var pacing peerAudioPacing
	if summary := pacing.summary(); summary != nil {
		t.Fatalf("empty pacing summary = %#v, want nil", summary)
	}
	pacing.observe(time.Unix(1, 0), [][]byte{{0xf8}})
	summary := pacing.summary()
	if len(summary) != 3 || summary["packets"] != 1 || summary["audio_ms"] != int64(20) || summary["playout_ms"] != int64(20) {
		t.Fatalf("single-packet pacing summary = %#v", summary)
	}
}

func TestInvokePeerStreamObservesAssistantOpus(t *testing.T) {
	stream := newFakeRelayStream()
	oggAudio, packets := testOggOpus(t)
	go func() {
		drainPushes(stream, 3)
		stream.in <- assistantText("s1", "done", false)
		stream.in <- &genx.MessageChunk{Part: &genx.Blob{MIMEType: "audio/ogg; codecs=opus", Data: oggAudio}, Ctrl: &genx.StreamCtrl{StreamID: "s1", Label: "assistant"}}
		stream.in <- assistantText("s1", "", true)
		stream.in <- &genx.MessageChunk{Part: &genx.Blob{MIMEType: "audio/ogg; codecs=opus"}, Ctrl: &genx.StreamCtrl{StreamID: "s1", Label: "assistant", EndOfStream: true}}
	}()
	var client string
	var role string
	var observed [][]byte
	open := func() (peerStream, error) { return stream, nil }
	result, err := invokePeerStream(context.Background(), nil, open, giztest.Step{
		ID: "turn", Client: "peer", PeerStream: &giztest.PeerStreamOperation{Mode: "text"},
	}, "hello", 0, func(gotClient, gotRole string, blob *genx.Blob, _ bool) error {
		gotPacket := observedAudioBytes(blob)
		client = gotClient
		role = gotRole
		if len(gotPacket) > 0 {
			observed = append(observed, gotPacket)
			gotPacket[0] = 9
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if client != "peer" || role != "assistant" || len(observed) != len(packets) || observed[0][0] != 9 || packets[0][0] == 9 {
		t.Fatalf("observer client=%q role=%q packet_count=%d source_count=%d", client, role, len(observed), len(packets))
	}
	pacing := result.assertion.(map[string]any)["audio_pacing"].(map[string]any)
	if pacing["packets"] != len(packets) || pacing["audio_ms"] != int64(40) {
		t.Fatalf("audio pacing = %#v", pacing)
	}
}

func TestInvokePeerStreamObservesUserBeforeAssistant(t *testing.T) {
	stream := newFakeRelayStream()
	go func() {
		drainPushes(stream, 3)
		stream.in <- assistantText("s1", "done", false)
		stream.in <- assistantBlob("s1", []byte{2}, false)
		stream.in <- assistantText("s1", "", true)
		stream.in <- assistantBlob("s1", nil, true)
	}()
	var roles []string
	_, err := invokePeerStream(context.Background(), nil, func() (peerStream, error) { return stream, nil }, giztest.Step{
		ID: "turn", Client: "peer", PeerStream: &giztest.PeerStreamOperation{Mode: "push-to-talk", HoldBeforeAudio: "0ms"},
	}, []byte{1}, 0, func(_ string, role string, _ *genx.Blob, end bool) error {
		if end {
			roles = append(roles, role)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(roles, []string{"user", "assistant"}) {
		t.Fatalf("observed roles = %v", roles)
	}
}

func TestInvokePeerStreamDoesNotWaitForUserPlaybackBeforePush(t *testing.T) {
	packets, err := appendRealtimeTailSilence(nil, playStartBuffer)
	if err != nil {
		t.Fatal(err)
	}
	var audio bytes.Buffer
	if err := codecconv.OpusPacketsToOgg(&audio, 16000, 1, packets); err != nil {
		t.Fatal(err)
	}
	output := &closeUnblocksPlayOutput{started: make(chan struct{}), closed: make(chan struct{})}
	session := &playSession{decoder: &fakePlayDecoder{samples: []int16{1}}, output: output}
	t.Cleanup(func() { _ = session.close() })
	stream := newFakeRelayStream()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, invokeErr := invokePeerStream(ctx, nil, func() (peerStream, error) { return stream, nil }, giztest.Step{
			ID: "turn", Client: "peer", PeerStream: &giztest.PeerStreamOperation{Mode: "push-to-talk", HoldBeforeAudio: "0ms"},
		}, audio.Bytes(), 0, session.observe)
		result <- invokeErr
	}()
	select {
	case <-output.started:
	case <-time.After(time.Second):
		t.Fatal("user playback did not start")
	}
	select {
	case <-stream.pushes:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("outbound turn waited for blocked local user playback")
	}
	cancel()
	_ = output.Close()
	select {
	case <-result:
	case <-time.After(time.Second):
		t.Fatal("peer stream did not stop after cancellation")
	}
}

func TestInvokePeerStreamPropagatesAudioObserverFailure(t *testing.T) {
	stream := newFakeRelayStream()
	go func() {
		drainPushes(stream, 3)
		stream.in <- assistantBlob("s1", testAudibleOpus(t), false)
		stream.in <- assistantText("s1", "done", false)
		stream.in <- assistantText("s1", "", true)
		stream.in <- assistantBlob("s1", nil, true)
	}()
	open := func() (peerStream, error) { return stream, nil }
	_, err := invokePeerStream(context.Background(), nil, open, giztest.Step{
		ID: "turn", Client: "peer", PeerStream: &giztest.PeerStreamOperation{Mode: "text"},
	}, "hello", 0, func(string, string, *genx.Blob, bool) error { return errors.New("speaker failed") })
	if err == nil || !strings.Contains(err.Error(), "speaker failed") {
		t.Fatalf("observer error = %v", err)
	}
}

func TestCurrentHistoryNameWithoutPriorEntries(t *testing.T) {
	result := map[string]any{"items": []any{map[string]any{"name": "history-1"}}}
	if got := firstCurrentHistoryName(result, nil, false); got != "history-1" {
		t.Fatalf("firstCurrentHistoryName() = %q, want history-1", got)
	}
	if got := firstCurrentHistoryName(map[string]any{}, nil, false); got != "" {
		t.Fatalf("firstCurrentHistoryName(empty) = %q", got)
	}
}

func TestStreamIDMatchesDerivedRealtimeSegment(t *testing.T) {
	for _, tc := range []struct {
		actual   string
		expected string
		want     bool
	}{
		{actual: "turn", expected: "turn", want: true},
		{actual: "turn:rt:2", expected: "turn", want: true},
		{actual: "turn-2:rt:1", expected: "turn-1", want: false},
		{actual: "turn", expected: "", want: false},
	} {
		if got := streamIDMatches(tc.actual, tc.expected); got != tc.want {
			t.Errorf("streamIDMatches(%q, %q) = %t, want %t", tc.actual, tc.expected, got, tc.want)
		}
	}
}

func TestAppendRealtimeTailSilence(t *testing.T) {
	input := [][]byte{{1, 2, 3}}
	packets, err := appendRealtimeTailSilence(input, 60*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if len(packets) != 4 {
		t.Fatalf("packet count = %d, want 4", len(packets))
	}
	if len(packets[1]) == 0 || len(packets[2]) == 0 || len(packets[3]) == 0 {
		t.Fatal("encoded silence contains an empty Opus packet")
	}
	if got := len(input); got != 1 {
		t.Fatalf("input packet slice mutated to length %d", got)
	}
}

// drainPushes waits for the peer_stream input turn to be pushed so a test can
// time stream events relative to the armed inactivity timer.
func drainPushes(stream *fakeRelayStream, count int) {
	for range count {
		select {
		case <-stream.pushes:
		case <-time.After(2 * time.Second):
			return
		}
	}
}

func finishAssistantTurn(stream *fakeRelayStream, id string) {
	stream.in <- assistantText(id, "done", false)
	stream.in <- assistantBlob(id, []byte{1, 2, 3}, false)
	stream.in <- assistantText(id, "", true)
	stream.in <- assistantBlob(id, nil, true)
}

func transcriptText(id, text string, eos bool) *genx.MessageChunk {
	return &genx.MessageChunk{
		Part: genx.Text(text),
		Ctrl: &genx.StreamCtrl{StreamID: id, Label: "transcript", EndOfStream: eos},
	}
}

func invokeFakePeerStream(ctx context.Context, op giztest.PeerStreamOperation, streams ...*fakeRelayStream) (operationResult, error) {
	index := 0
	open := func() (peerStream, error) {
		if index >= len(streams) {
			return nil, fmt.Errorf("unexpected PeerStream open %d", index)
		}
		stream := streams[index]
		index++
		return stream, nil
	}
	return invokePeerStream(ctx, nil, open, giztest.Step{ID: "turn", PeerStream: &op}, "hello", 0)
}

func TestInvokePeerStreamRearmsRetainedRealtimeSession(t *testing.T) {
	stream := newFakeRelayStream()
	sessions := newPeerStreamSessions()
	t.Cleanup(func() { _ = sessions.Close() })
	openCount := 0
	open := func() (peerStream, error) {
		openCount++
		return stream, nil
	}
	requireAudio := false
	firstStep := giztest.Step{ID: "first", Client: "peer", PeerStream: &giztest.PeerStreamOperation{
		Mode: "realtime", Session: "microphone", KeepOpen: true,
		Completion: "first_response", FirstTextTimeout: "1s", RequireAudio: &requireAudio,
	}}
	firstStreamID := make(chan string, 1)
	go func() {
		for i := range 202 {
			chunk := <-stream.pushes
			if i == 0 {
				firstStreamID <- chunk.Ctrl.StreamID
			}
		}
		stream.in <- assistantText("assistant-1", "ready", false)
	}()
	first, err := invokePeerStreamWithSessions(context.Background(), nil, open, sessions, firstStep, []byte{1}, 0)
	if err != nil {
		t.Fatalf("retain realtime session: %v", err)
	}
	oldID := <-firstStreamID
	if first.evidence["session_retained"] != true || openCount != 1 {
		t.Fatalf("first evidence=%#v open_count=%d", first.evidence, openCount)
	}
	stream.in <- &genx.MessageChunk{Part: &genx.Blob{MIMEType: "audio/opus"}, Ctrl: &genx.StreamCtrl{
		StreamID: oldID, Label: "user", EndOfStream: true,
		ErrorCode: "INPUT_ROUTE_RELOADED", Error: "input route reloaded", ErrorRetryable: true,
	}}
	secondStep := giztest.Step{ID: "second", Client: "peer", PeerStream: &giztest.PeerStreamOperation{
		Mode: "realtime", Session: "microphone", AwaitRearm: "INPUT_ROUTE_RELOADED",
		KeepOpen: true, Completion: "first_response", FirstTextTimeout: "1s", RequireAudio: &requireAudio,
	}}
	secondStreamID := make(chan string, 1)
	go func() {
		for i := range 202 {
			chunk := <-stream.pushes
			if i == 0 {
				secondStreamID <- chunk.Ctrl.StreamID
			}
		}
		stream.in <- assistantText("assistant-2", "ready again", false)
	}()
	second, err := invokePeerStreamWithSessions(context.Background(), nil, open, sessions, secondStep, []byte{1}, 0)
	if err != nil {
		t.Fatalf("re-arm retained realtime session: %v", err)
	}
	newID := <-secondStreamID
	if newID == oldID || openCount != 1 || second.evidence["reload_eos_observed"] != true || second.evidence["replacement_bos_sent"] != true || second.evidence["stream_id_changed"] != true || second.evidence["session_connection_reused"] != true || second.evidence["session_retained"] != true {
		t.Fatalf("old_id=%q new_id=%q open_count=%d evidence=%#v", oldID, newID, openCount, second.evidence)
	}
	select {
	case <-stream.closed:
		t.Fatal("re-retained session closed after the second step")
	default:
	}
	stream.in <- &genx.MessageChunk{Part: &genx.Blob{MIMEType: "audio/opus"}, Ctrl: &genx.StreamCtrl{
		StreamID: newID, Label: "user", EndOfStream: true,
		ErrorCode: "INPUT_ROUTE_RELOADED", Error: "input route reloaded", ErrorRetryable: true,
	}}
	thirdStreamID := make(chan string, 1)
	go func() {
		for i := range 202 {
			chunk := <-stream.pushes
			if i == 0 {
				thirdStreamID <- chunk.Ctrl.StreamID
			}
		}
		stream.in <- assistantText("assistant-3", "ready once more", false)
	}()
	third, err := invokePeerStreamWithSessions(context.Background(), nil, open, sessions, giztest.Step{ID: "third", Client: "peer", PeerStream: &giztest.PeerStreamOperation{
		Mode: "realtime", Session: "microphone", AwaitRearm: "INPUT_ROUTE_RELOADED",
		Completion: "first_response", FirstTextTimeout: "1s", RequireAudio: &requireAudio,
	}}, []byte{1}, 0)
	if err != nil {
		t.Fatalf("consume re-retained realtime session: %v", err)
	}
	newestID := <-thirdStreamID
	if newestID == newID || openCount != 1 || third.evidence["stream_id_changed"] != true {
		t.Fatalf("second_id=%q third_id=%q open_count=%d evidence=%#v", newID, newestID, openCount, third.evidence)
	}
	select {
	case <-stream.closed:
	default:
		t.Fatal("consumed session was not closed")
	}
}

func TestInvokePeerStreamRearmRejectsAssistantTerminalErrors(t *testing.T) {
	for _, afterRearm := range []bool{false, true} {
		for _, terminal := range []genx.StreamCtrl{
			{ErrorCode: "STREAM_ERROR", Error: "user message must contain text"},
			{Error: "interrupted"},
			{ErrorCode: "MODEL_ERROR"},
		} {
			t.Run(fmt.Sprintf("after_rearm=%t/code=%s/message=%s", afterRearm, terminal.ErrorCode, terminal.Error), func(t *testing.T) {
				stream := newFakeRelayStream()
				sessions := newPeerStreamSessions()
				t.Cleanup(func() { _ = sessions.Close() })
				session := newPeerStreamSession("peer", stream)
				session.streamID = "old-route"
				session.startReader()
				if err := sessions.add("microphone", session); err != nil {
					t.Fatal(err)
				}
				terminal.StreamID = "opening"
				terminal.Label = "assistant"
				terminal.EndOfStream = true
				failed := &genx.MessageChunk{Part: genx.Text(""), Ctrl: &terminal}
				if afterRearm {
					stream.in <- &genx.MessageChunk{Part: &genx.Blob{MIMEType: "audio/opus"}, Ctrl: &genx.StreamCtrl{
						StreamID: "old-route", Label: "user", EndOfStream: true,
						ErrorCode: "INPUT_ROUTE_RELOADED", Error: "input route reloaded", ErrorRetryable: true,
					}}
				}
				if !afterRearm {
					stream.in <- failed
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				go func() {
					sent := false
					for {
						select {
						case <-stream.pushes:
							if afterRearm && !sent {
								stream.in <- failed
								sent = true
							}
						case <-ctx.Done():
							return
						}
					}
				}()
				result, err := invokePeerStreamWithSessions(ctx, nil, func() (peerStream, error) {
					t.Fatal("rearm must reuse its session")
					return nil, nil
				}, sessions, giztest.Step{ID: "rearm", Client: "peer", PeerStream: &giztest.PeerStreamOperation{
					Mode: "realtime", Session: "microphone", AwaitRearm: "INPUT_ROUTE_RELOADED",
				}}, []byte{1}, 0)
				if err == nil || !strings.Contains(err.Error(), "assistant terminal error") {
					t.Fatalf("error = %v", err)
				}
				if result.evidence["reload_eos_observed"] != afterRearm {
					t.Fatalf("evidence = %#v", result.evidence)
				}
				select {
				case <-stream.closed:
				default:
					t.Fatal("failed session was not closed")
				}
			})
		}
	}
}

func TestInvokePeerStreamAwaitRearmTimesOutWithCausalEvidence(t *testing.T) {
	stream := newFakeRelayStream()
	sessions := newPeerStreamSessions()
	session := newPeerStreamSession("peer", stream)
	session.streamID = "old-route"
	if err := sessions.add("microphone", session); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	result, err := invokePeerStreamWithSessions(ctx, nil, func() (peerStream, error) {
		t.Fatal("await_rearm opened a replacement PeerStream")
		return nil, nil
	}, sessions, giztest.Step{ID: "second", Client: "peer", PeerStream: &giztest.PeerStreamOperation{
		Mode: "realtime", Session: "microphone", AwaitRearm: "INPUT_ROUTE_RELOADED",
	}}, []byte{1}, 0)
	if err == nil || !strings.Contains(err.Error(), "timed out waiting for re-arm INPUT_ROUTE_RELOADED") {
		t.Fatalf("error = %v", err)
	}
	if result.evidence["reload_eos_observed"] != false || result.evidence["replacement_bos_sent"] != false || result.evidence["stream_id_changed"] != false || result.evidence["session_connection_reused"] != true {
		t.Fatalf("evidence = %#v", result.evidence)
	}
	if _, leaked := result.evidence["old_stream_id"]; leaked {
		t.Fatalf("evidence leaked a raw stream ID: %#v", result.evidence)
	}
	select {
	case <-stream.closed:
	default:
		t.Fatal("timed-out retained session was not closed")
	}
}

func TestInvokePeerStreamAwaitRearmPreservesSuccessfulBOSEvidenceOnResponseTimeout(t *testing.T) {
	stream := newFakeRelayStream()
	sessions := newPeerStreamSessions()
	session := newPeerStreamSession("peer", stream)
	session.streamID = "old-route"
	session.startReader()
	if err := sessions.add("microphone", session); err != nil {
		t.Fatal(err)
	}
	stream.in <- &genx.MessageChunk{Part: &genx.Blob{MIMEType: "audio/opus"}, Ctrl: &genx.StreamCtrl{
		StreamID: "old-route", Label: "user", EndOfStream: true,
		ErrorCode: "INPUT_ROUTE_RELOADED", Error: "input route reloaded", ErrorRetryable: true,
	}}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(context.Canceled)
	firstReplacement := make(chan *genx.MessageChunk, 1)
	go func() {
		for i := range 202 {
			chunk := <-stream.pushes
			if i == 0 {
				firstReplacement <- chunk
			}
		}
		cancel(context.DeadlineExceeded)
	}()
	result, err := invokePeerStreamWithSessions(ctx, nil, func() (peerStream, error) {
		t.Fatal("await_rearm opened a replacement PeerStream")
		return nil, nil
	}, sessions, giztest.Step{ID: "second", Client: "peer", PeerStream: &giztest.PeerStreamOperation{
		Mode: "realtime", Session: "microphone", AwaitRearm: "INPUT_ROUTE_RELOADED",
	}}, []byte{1}, 0)
	if err == nil || !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("error = %v", err)
	}
	first := <-firstReplacement
	if first.Ctrl == nil || !first.IsBeginOfStream() || first.Ctrl.StreamID == "" || first.Ctrl.StreamID == "old-route" || first.Ctrl.Label != "user" {
		t.Fatalf("first replacement chunk = %#v", first)
	}
	if result.evidence["reload_eos_observed"] != true || result.evidence["replacement_bos_sent"] != true || result.evidence["stream_id_changed"] != true || result.evidence["session_connection_reused"] != true {
		t.Fatalf("evidence = %#v", result.evidence)
	}
	select {
	case <-stream.closed:
	default:
		t.Fatal("response-timeout retained session was not closed")
	}
}

func TestInvokePeerStreamIdleTimeoutAllowsLongReply(t *testing.T) {
	stream := newFakeRelayStream()
	go func() {
		drainPushes(stream, 3)
		for i := range 6 {
			time.Sleep(30 * time.Millisecond)
			stream.in <- assistantText("s1", fmt.Sprintf("part %d", i), false)
		}
		finishAssistantTurn(stream, "s1")
	}()
	result, err := invokeFakePeerStream(context.Background(), giztest.PeerStreamOperation{Mode: "text", IdleTimeout: "120ms"}, stream)
	if err != nil {
		t.Fatalf("long reply failed: %v", err)
	}
	if result.evidence["idle_timeout_ms"] != int64(120) {
		t.Fatalf("idle_timeout_ms = %#v", result.evidence["idle_timeout_ms"])
	}
	if last, _ := result.evidence["last_event_ms"].(int64); last <= 0 {
		t.Fatalf("last_event_ms = %#v", result.evidence["last_event_ms"])
	}
	if _, ok := result.evidence["deadline"]; ok {
		t.Fatalf("passing evidence names a deadline: %#v", result.evidence)
	}
}

func TestInvokePeerStreamIdleTimeoutFailsOnStall(t *testing.T) {
	stream := newFakeRelayStream()
	go func() {
		drainPushes(stream, 3)
		stream.in <- assistantText("s1", "hello", false)
	}()
	result, err := invokeFakePeerStream(context.Background(), giztest.PeerStreamOperation{Mode: "text", IdleTimeout: "50ms"}, stream)
	if err == nil || !strings.HasPrefix(err.Error(), "peer_stream idle timeout exceeded after 50ms") || !strings.Contains(err.Error(), "deadline=idle_timeout") {
		t.Fatalf("error = %v", err)
	}
	if result.evidence["deadline"] != "idle_timeout" || result.evidence["events"] != 1 || result.evidence["idle_timeout_ms"] != int64(50) {
		t.Fatalf("evidence = %#v", result.evidence)
	}
	if _, ok := result.evidence["last_event_ms"].(int64); !ok {
		t.Fatalf("evidence lacks last_event_ms: %#v", result.evidence)
	}
}

func TestInvokePeerStreamStepTimeoutWinsOverIdleTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	stream := newFakeRelayStream()
	go func() {
		drainPushes(stream, 3)
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
				stream.in <- assistantText("s1", "still streaming", false)
			}
		}
	}()
	result, err := invokeFakePeerStream(ctx, giztest.PeerStreamOperation{Mode: "text", IdleTimeout: "1s"}, stream)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "deadline=timeout") {
		t.Fatalf("error = %v", err)
	}
	if result.evidence["deadline"] != "timeout" || result.evidence["idle_timeout_ms"] != int64(1000) {
		t.Fatalf("evidence = %#v", result.evidence)
	}
	if events, _ := result.evidence["events"].(int); events < 2 {
		t.Fatalf("events = %#v, want a streaming reply", result.evidence["events"])
	}
}

func TestInvokePeerStreamWithoutIdleTimeoutWaitsThroughGaps(t *testing.T) {
	stream := newFakeRelayStream()
	go func() {
		drainPushes(stream, 3)
		stream.in <- assistantText("s1", "hello", false)
		time.Sleep(120 * time.Millisecond)
		finishAssistantTurn(stream, "s1")
	}()
	result, err := invokeFakePeerStream(context.Background(), giztest.PeerStreamOperation{Mode: "text"}, stream)
	if err != nil {
		t.Fatalf("reply without idle_timeout failed: %v", err)
	}
	if _, ok := result.evidence["idle_timeout_ms"]; ok {
		t.Fatalf("evidence reports idle_timeout_ms without idle_timeout: %#v", result.evidence)
	}
	if last, _ := result.evidence["last_event_ms"].(int64); last <= 0 {
		t.Fatalf("last_event_ms = %#v", result.evidence["last_event_ms"])
	}
}

func TestInvokePeerStreamFirstResponseReturnsWithoutEOS(t *testing.T) {
	stream := newFakeRelayStream()
	go func() {
		drainPushes(stream, 3)
		stream.in <- transcriptText("user-1", "question", false)
		stream.in <- assistantText("s1", "hello", false)
		stream.in <- assistantBlob("s1", testAudibleOpus(t), false)
	}()
	result, err := invokeFakePeerStream(context.Background(), giztest.PeerStreamOperation{
		Mode: "text", Completion: "first_response", FirstTextTimeout: "100ms", FirstAudioTimeout: "150ms",
	}, stream)
	if err != nil {
		t.Fatalf("first response failed: %v", err)
	}
	object, _ := result.assertion.(map[string]any)
	if object["text_eos"] != false || object["audio_eos"] != false {
		t.Fatalf("first response waited for terminal output: %#v", object)
	}
	if object["events"] != 3 || object["first_transcript_ms"] == nil || object["first_text_ms"] == nil || object["first_audio_ms"] == nil {
		t.Fatalf("first response assertion = %#v", object)
	}
	select {
	case <-stream.closed:
	case <-time.After(time.Second):
		t.Fatal("first response did not close its probe stream")
	}
}

func TestInvokePeerStreamFirstResponseSelectedModalities(t *testing.T) {
	textRequired, audioRequired := true, true
	textDisabled, audioDisabled := false, false
	for _, tc := range []struct {
		name string
		op   giztest.PeerStreamOperation
		send func(*fakeRelayStream)
	}{
		{
			name: "text only",
			op: giztest.PeerStreamOperation{
				Mode: "text", Completion: "first_response", FirstTextTimeout: "100ms",
				RequireText: &textRequired, RequireAudio: &audioDisabled,
			},
			send: func(stream *fakeRelayStream) { stream.in <- assistantText("s1", "hello", false) },
		},
		{
			name: "audio only",
			op: giztest.PeerStreamOperation{
				Mode: "text", Completion: "first_response", FirstAudioTimeout: "100ms",
				RequireText: &textDisabled, RequireAudio: &audioRequired,
			},
			send: func(stream *fakeRelayStream) { stream.in <- assistantBlob("s1", testAudibleOpus(t), false) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := newFakeRelayStream()
			go func() {
				drainPushes(stream, 3)
				tc.send(stream)
			}()
			result, err := invokeFakePeerStream(context.Background(), tc.op, stream)
			if err != nil {
				t.Fatalf("selected first response failed: %v", err)
			}
			object := result.assertion.(map[string]any)
			if object["events"] != 1 {
				t.Fatalf("first response assertion = %#v", object)
			}
			if object["first_transcript_ms"] != int64(0) {
				t.Fatalf("missing transcript evidence = %#v, want zero", object["first_transcript_ms"])
			}
		})
	}
}

func TestInvokePeerStreamFirstResponseSelectedModalityDeadlines(t *testing.T) {
	textRequired, audioRequired := true, true
	textDisabled, audioDisabled := false, false
	for _, tc := range []struct {
		name     string
		op       giztest.PeerStreamOperation
		deadline string
	}{
		{
			name: "text only",
			op: giztest.PeerStreamOperation{
				Mode: "text", Completion: "first_response", FirstTextTimeout: "30ms",
				RequireText: &textRequired, RequireAudio: &audioDisabled,
			},
			deadline: "first_text_timeout",
		},
		{
			name: "audio only",
			op: giztest.PeerStreamOperation{
				Mode: "text", Completion: "first_response", FirstAudioTimeout: "30ms",
				RequireText: &textDisabled, RequireAudio: &audioRequired,
			},
			deadline: "first_audio_timeout",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := newFakeRelayStream()
			go drainPushes(stream, 3)
			result, err := invokeFakePeerStream(context.Background(), tc.op, stream)
			if !errors.Is(err, context.DeadlineExceeded) || result.evidence["deadline"] != tc.deadline || !strings.Contains(err.Error(), "deadline="+tc.deadline) {
				t.Fatalf("result = %#v, error = %v", result, err)
			}
		})
	}
}

func TestInvokePeerStreamFirstResponseSelectedModalityHonorsContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	stream := newFakeRelayStream()
	go drainPushes(stream, 3)
	audioDisabled := false
	result, err := invokeFakePeerStream(ctx, giztest.PeerStreamOperation{
		Mode: "text", Completion: "first_response", FirstTextTimeout: "1s", RequireAudio: &audioDisabled,
	}, stream)
	if !errors.Is(err, context.DeadlineExceeded) || result.evidence["deadline"] != "timeout" || !strings.Contains(err.Error(), "deadline=timeout") {
		t.Fatalf("result = %#v, error = %v", result, err)
	}
}

func TestInvokePeerStreamFirstResponseDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name       string
		send       func(*fakeRelayStream)
		textLimit  string
		audioLimit string
		deadline   string
	}{
		{
			name: "text", textLimit: "30ms", audioLimit: "100ms", deadline: "first_text_timeout",
			send: func(stream *fakeRelayStream) { stream.in <- assistantBlob("s1", testAudibleOpus(t), false) },
		},
		{
			name: "audio", textLimit: "100ms", audioLimit: "30ms", deadline: "first_audio_timeout",
			send: func(stream *fakeRelayStream) { stream.in <- assistantText("s1", "hello", false) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := newFakeRelayStream()
			go func() {
				drainPushes(stream, 3)
				tc.send(stream)
			}()
			result, err := invokeFakePeerStream(context.Background(), giztest.PeerStreamOperation{
				Mode: "text", Completion: "first_response", FirstTextTimeout: tc.textLimit, FirstAudioTimeout: tc.audioLimit,
			}, stream)
			if !errors.Is(err, context.DeadlineExceeded) || result.evidence["deadline"] != tc.deadline || !strings.Contains(err.Error(), "deadline="+tc.deadline) {
				t.Fatalf("result = %#v, error = %v", result, err)
			}
		})
	}
}

func TestInvokePeerStreamFirstResponseDeadlineStartsAfterInput(t *testing.T) {
	stream := newFakeRelayStream()
	stream.pushes = make(chan *genx.MessageChunk)
	go func() {
		for range 3 {
			time.Sleep(30 * time.Millisecond)
			<-stream.pushes
		}
		stream.in <- transcriptText("user-1", "question", false)
		stream.in <- assistantText("s1", "hello", false)
	}()
	audioDisabled := false
	result, err := invokeFakePeerStream(context.Background(), giztest.PeerStreamOperation{
		Mode: "text", Completion: "first_response", FirstTextTimeout: "20ms", RequireAudio: &audioDisabled,
	}, stream)
	if err != nil {
		t.Fatalf("input time counted against first response deadline: %v", err)
	}
	if textMS := result.evidence["first_text_ms"].(int64); textMS >= 20 {
		t.Fatalf("first_text_ms = %d, want response-only latency", textMS)
	}
	if transcriptMS := result.evidence["first_transcript_ms"].(int64); transcriptMS >= 20 {
		t.Fatalf("first_transcript_ms = %d, want response-only latency", transcriptMS)
	}
}

func TestInvokePeerStreamTerminalLatencyKeepsOperationClock(t *testing.T) {
	stream := newFakeRelayStream()
	stream.pushes = make(chan *genx.MessageChunk)
	go func() {
		for range 3 {
			time.Sleep(20 * time.Millisecond)
			<-stream.pushes
		}
		finishAssistantTurn(stream, "s1")
	}()
	result, err := invokeFakePeerStream(context.Background(), giztest.PeerStreamOperation{Mode: "text"}, stream)
	if err != nil {
		t.Fatal(err)
	}
	if textMS := result.evidence["first_text_ms"].(int64); textMS < 60 {
		t.Fatalf("terminal first_text_ms = %d, want operation clock including input push", textMS)
	}
}

func TestPeerStreamFirstResponseArrivalWinsSchedulingRace(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunk  *genx.MessageChunk
		within func(*peerStreamFirstResponseArrivals, time.Duration) bool
	}{
		{name: "text", chunk: assistantText("s1", "hello", false), within: (*peerStreamFirstResponseArrivals).firstTextWithin},
		{name: "audio", chunk: assistantBlob("s1", testAudibleOpus(t), false), within: (*peerStreamFirstResponseArrivals).firstAudioWithin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := newFakeRelayStream()
			defer func() { _ = stream.Close() }()
			arrivals := &peerStreamFirstResponseArrivals{started: time.Now()}
			next := readPeerStream(t.Context(), stream, arrivals)
			stream.in <- tc.chunk
			deadline := time.NewTimer(40 * time.Millisecond)
			defer deadline.Stop()
			for !tc.within(arrivals, 40*time.Millisecond) {
				select {
				case <-deadline.C:
					t.Fatal("reader did not record the response before its deadline")
				default:
					time.Sleep(time.Millisecond)
				}
			}
			time.Sleep(50 * time.Millisecond)
			if !tc.within(arrivals, 40*time.Millisecond) {
				t.Fatal("an on-time queued response became a scheduling timeout")
			}
			if result := <-next; result.chunk != tc.chunk {
				t.Fatalf("queued result = %#v", result)
			}
		})
	}
}

func TestInvokePeerStreamIdleTimeoutRearmsAfterInterrupt(t *testing.T) {
	first := newFakeRelayStream()
	second := newFakeRelayStream()
	go func() {
		drainPushes(first, 3)
		first.in <- assistantText("s1", "first reply", false)
		// The interrupting turn is pushed on the reopened stream; the idle
		// timer must restart from that push, not from the last first-stream event.
		drainPushes(second, 3)
		time.Sleep(110 * time.Millisecond)
		finishAssistantTurn(second, "s2")
	}()
	result, err := invokeFakePeerStream(context.Background(), giztest.PeerStreamOperation{Mode: "text", InterruptAfter: "50ms", IdleTimeout: "150ms"}, first, second)
	if err != nil {
		t.Fatalf("interrupted turn failed: %v", err)
	}
	object, _ := result.assertion.(map[string]any)
	if object["interrupted"] != true {
		t.Fatalf("assertion = %#v", object)
	}
	if result.evidence["idle_timeout_ms"] != int64(150) {
		t.Fatalf("evidence = %#v", result.evidence)
	}
}

func TestInvokePeerStreamInterruptsAudioOnlyReply(t *testing.T) {
	first := newFakeRelayStream()
	second := newFakeRelayStream()
	audio := testAudibleOpus(t)
	go func() {
		drainPushes(first, 3)
		first.in <- assistantBlob("s1", audio, false)
		drainPushes(second, 3)
		finishAssistantTurn(second, "s2")
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := invokeFakePeerStream(ctx, giztest.PeerStreamOperation{
		Mode: "text", InterruptAfter: "40ms", IdleTimeout: "200ms",
	}, first, second)
	if err != nil {
		t.Fatalf("audio-only reply was not interrupted: %v", err)
	}
	if object, _ := result.assertion.(map[string]any); object["interrupted"] != true {
		t.Fatalf("interrupt assertion = %#v", result.assertion)
	}
}

func TestInvokePeerStreamSilentAudioDoesNotStartInterrupt(t *testing.T) {
	first := newFakeRelayStream()
	silence, err := appendRealtimeTailSilence(nil, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		drainPushes(first, 3)
		first.in <- assistantBlob("s1", silence[0], false)
	}()
	result, err := invokeFakePeerStream(context.Background(), giztest.PeerStreamOperation{
		Mode: "text", InterruptAfter: "40ms", IdleTimeout: "100ms",
	}, first)
	if err == nil || !strings.Contains(err.Error(), "deadline=idle_timeout") || !strings.Contains(err.Error(), "interrupt_sent=false") {
		t.Fatalf("silent audio result = %#v, error = %v", result, err)
	}
}

func TestInvokePeerStreamIdleTimeoutSuspendedDuringInterruptReplacement(t *testing.T) {
	first := newFakeRelayStream()
	second := newFakeRelayStream()
	// Unbuffered pushes make the replacement turn block until the test drains
	// it, which happens only after the whole idle_timeout has elapsed.
	second.pushes = make(chan *genx.MessageChunk)
	go func() {
		drainPushes(first, 3)
		first.in <- assistantText("s1", "first reply", false)
		time.Sleep(150 * time.Millisecond)
		drainPushes(second, 3)
		finishAssistantTurn(second, "s2")
	}()
	result, err := invokeFakePeerStream(context.Background(), giztest.PeerStreamOperation{Mode: "text", InterruptAfter: "40ms", IdleTimeout: "100ms"}, first, second)
	if err != nil {
		t.Fatalf("blocked replacement push tripped the idle bound: %v", err)
	}
	if object, _ := result.assertion.(map[string]any); object["interrupted"] != true {
		t.Fatalf("assertion = %#v", object)
	}
}

func TestInvokePeerStreamIdleTimeoutAppliesAfterInterruptReplacement(t *testing.T) {
	first := newFakeRelayStream()
	second := newFakeRelayStream()
	go func() {
		drainPushes(first, 3)
		first.in <- assistantText("s1", "first reply", false)
		drainPushes(second, 3)
		// The reopened stream never answers the interrupting turn.
	}()
	result, err := invokeFakePeerStream(context.Background(), giztest.PeerStreamOperation{Mode: "text", InterruptAfter: "40ms", IdleTimeout: "80ms"}, first, second)
	if err == nil || !strings.Contains(err.Error(), "deadline=idle_timeout") || !strings.Contains(err.Error(), "interrupt_sent=true") {
		t.Fatalf("error = %v", err)
	}
	if result.evidence["deadline"] != "idle_timeout" {
		t.Fatalf("evidence = %#v", result.evidence)
	}
}

func listenStep(duration string) giztest.Step {
	return giztest.Step{ID: "listen", Client: "peer", PeerStream: &giztest.PeerStreamOperation{Mode: "listen", Duration: duration}}
}

func TestListenPeerStreamCapturesReceivedOpusFromAnyLabel(t *testing.T) {
	stream := newFakeRelayStream()
	packets := testAudibleOpusPackets(t, 2)
	wantBytes := 0
	for _, packet := range packets {
		wantBytes += len(packet)
	}
	stream.in <- &genx.MessageChunk{Part: genx.Text("hello"), Ctrl: &genx.StreamCtrl{StreamID: "remote-a", Label: "participant-a"}}
	stream.in <- &genx.MessageChunk{Part: &genx.Blob{MIMEType: "audio/opus", Data: packets[0]}, Ctrl: &genx.StreamCtrl{StreamID: "remote-a", Label: "participant-a"}}
	stream.in <- &genx.MessageChunk{Part: &genx.Blob{MIMEType: "audio/opus", Data: packets[1]}, Ctrl: &genx.StreamCtrl{StreamID: "remote-b", Label: "participant-b"}}
	stream.in <- &genx.MessageChunk{Part: &genx.Blob{MIMEType: "text/plain"}, Ctrl: &genx.StreamCtrl{StreamID: "remote-a", Label: "participant-a", EndOfStream: true}}
	started := time.Now()
	result, err := listenPeerStream(context.Background(), stream, listenStep("250ms"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed < 250*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("listen returned after %s, want the declared duration", elapsed)
	}
	object := result.assertion.(map[string]any)
	if object["audio_bytes"] != wantBytes || object["packets"] != 2 || object["events"] != 4 || object["streams"] != 2 {
		t.Fatalf("listen result = %#v", object)
	}
	if first, _ := object["first_audio_ms"].(int64); first < 1 {
		t.Fatalf("first_audio_ms = %v", object["first_audio_ms"])
	}
	if texts, _ := object["text"].([]string); len(texts) != 1 {
		t.Fatalf("text fragments = %#v", object["text"])
	}
	audio, ok := object["audio"].([]byte)
	if !ok || !bytes.HasPrefix(audio, []byte("OggS")) {
		t.Fatalf("captured audio is not Ogg: %#v", object["audio"])
	}
	decoded, err := decodeOpusPackets(audio)
	if err != nil || len(decoded) != 2 {
		t.Fatalf("captured Ogg decodes to %d packets, err %v", len(decoded), err)
	}
	if result.evidence["audio_bytes"] != wantBytes || result.evidence["mode"] != "listen" || result.evidence["duration_ms"] != int64(250) {
		t.Fatalf("listen evidence = %#v", result.evidence)
	}
	if _, present := result.evidence["audio"]; present {
		t.Fatal("listen evidence leaks audio payload")
	}
	if _, present := object["audio_pacing"]; !present {
		t.Fatalf("listen result lacks audio_pacing: %#v", object)
	}
}

func TestListenPeerStreamAcceptsSilence(t *testing.T) {
	stream := newFakeRelayStream()
	result, err := listenPeerStream(context.Background(), stream, listenStep("50ms"), 4096)
	if err != nil {
		t.Fatal(err)
	}
	object := result.assertion.(map[string]any)
	if object["audio_bytes"] != 0 || object["packets"] != 0 || object["events"] != 0 {
		t.Fatalf("silent listen result = %#v", object)
	}
	if _, present := object["audio"]; present {
		t.Fatal("silent listen produced audio")
	}
	if _, present := object["audio_pacing"]; present {
		t.Fatal("silent listen produced audio_pacing")
	}
	if object["first_text_ms"] != int64(0) || object["first_transcript_ms"] != int64(0) || object["first_audio_ms"] != int64(0) {
		t.Fatalf("silent listen reported arrival times: %#v", object)
	}
}

// TestListenPeerStreamRecordsFirstTextArrival covers the agent-initiated
// greeting: only a listen step observes it, so its first text must be timed on
// the same clock as its first audio, with an explicit transcript label kept
// separate from the assistant's own reply.
func TestListenPeerStreamRecordsFirstTextArrival(t *testing.T) {
	stream := newFakeRelayStream()
	stream.in <- &genx.MessageChunk{Part: genx.Text("peer said this"), Ctrl: &genx.StreamCtrl{StreamID: "remote-a", Label: "transcript"}}
	go func() {
		time.Sleep(80 * time.Millisecond)
		stream.in <- &genx.MessageChunk{Part: genx.Text("   "), Ctrl: &genx.StreamCtrl{StreamID: "remote-b", Label: "participant-b"}}
		stream.in <- &genx.MessageChunk{Part: genx.Text("hello there"), Ctrl: &genx.StreamCtrl{StreamID: "remote-b", Label: "participant-b"}}
	}()
	result, err := listenPeerStream(context.Background(), stream, listenStep("300ms"), 0)
	if err != nil {
		t.Fatal(err)
	}
	object := result.assertion.(map[string]any)
	transcriptMS, _ := object["first_transcript_ms"].(int64)
	textMS, _ := object["first_text_ms"].(int64)
	if transcriptMS < 1 || transcriptMS >= 60 {
		t.Fatalf("first_transcript_ms = %v, want the transcript arrival", object["first_transcript_ms"])
	}
	if textMS < 80 {
		t.Fatalf("first_text_ms = %v, want the assistant fragment arrival on the listen clock", object["first_text_ms"])
	}
	if object["first_audio_ms"] != int64(0) {
		t.Fatalf("first_audio_ms = %v, want zero without audio", object["first_audio_ms"])
	}
	if texts, _ := object["text"].([]string); len(texts) != 2 {
		t.Fatalf("text fragments = %#v", object["text"])
	}
	if result.evidence["first_text_ms"] != textMS || result.evidence["first_transcript_ms"] != transcriptMS {
		t.Fatalf("listen evidence = %#v", result.evidence)
	}
}

func TestListenPeerStreamEnforcesCaptureBound(t *testing.T) {
	stream := newFakeRelayStream()
	_, packets := testOggOpus(t)
	for _, packet := range packets {
		stream.in <- &genx.MessageChunk{Part: &genx.Blob{MIMEType: "audio/opus", Data: packet}, Ctrl: &genx.StreamCtrl{StreamID: "remote", Label: "participant"}}
	}
	_, err := listenPeerStream(context.Background(), stream, listenStep("1s"), len(packets[0]))
	if err == nil || !strings.Contains(err.Error(), "exceeds output variable max_bytes") {
		t.Fatalf("capture bound error = %v", err)
	}
}

func TestListenPeerStreamFailsOnEarlyCloseAndCancellation(t *testing.T) {
	closed := newFakeRelayStream()
	close(closed.in)
	result, err := listenPeerStream(context.Background(), closed, listenStep("1s"), 0)
	if err == nil || !strings.Contains(err.Error(), "closed before the listen duration") || result.evidence["events"] != 0 {
		t.Fatalf("early close error = %v, evidence %#v", err, result.evidence)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	result, err = listenPeerStream(ctx, newFakeRelayStream(), listenStep("10s"), 0)
	if !errors.Is(err, context.DeadlineExceeded) || result.evidence["deadline"] != "timeout" {
		t.Fatalf("cancellation error = %v, evidence %#v", err, result.evidence)
	}
}

func TestInvokePeerStreamListenModeUsesListenPath(t *testing.T) {
	stream := newFakeRelayStream()
	result, err := invokePeerStream(context.Background(), nil, func() (peerStream, error) { return stream, nil }, listenStep("20ms"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if result.evidence["mode"] != "listen" || len(stream.pushes) != 0 {
		t.Fatalf("listen pushed input or used the wrong path: %#v pushes=%d", result.evidence, len(stream.pushes))
	}
	select {
	case <-stream.closed:
	default:
		t.Fatal("listen stream was not closed")
	}
}

func emptyRoute(id, mimeType string, bos bool) *genx.MessageChunk {
	var part genx.Part = genx.Text("")
	if mimeType != "text/plain" {
		part = &genx.Blob{MIMEType: mimeType}
	}
	return &genx.MessageChunk{Part: part, Ctrl: &genx.StreamCtrl{StreamID: id, Label: "assistant", BeginOfStream: bos, EndOfStream: !bos}}
}

func TestInvokePeerStreamEmptyInputSendsTurnWithoutAudio(t *testing.T) {
	stream := newFakeRelayStream()
	step := giztest.Step{ID: "turn", Client: "peer", PeerStream: &giztest.PeerStreamOperation{Mode: "push-to-talk", EmptyInput: true}}
	result, err := invokePeerStream(context.Background(), nil, func() (peerStream, error) { return stream, nil }, step, nil, 0)
	if err != nil {
		t.Fatalf("empty turn failed: %v", err)
	}
	if got := len(stream.pushes); got != 2 {
		t.Fatalf("pushed chunks = %d, want control BOS and EOS without an audio channel", got)
	}
	first, second := <-stream.pushes, <-stream.pushes
	for _, chunk := range []*genx.MessageChunk{first, second} {
		if chunk.Part != nil {
			t.Fatalf("empty turn opened a content channel: %#v", chunk.Part)
		}
	}
	if !first.IsBeginOfStream() || !second.IsEndOfStream() {
		t.Fatalf("empty turn boundaries = bos:%t eos:%t", first.IsBeginOfStream(), second.IsEndOfStream())
	}
	object := result.assertion.(map[string]any)
	if object["text_eos"] != false || object["audio_eos"] != false || object["audio_bytes"] != 0 || object["response_count"] != 0 {
		t.Fatalf("empty turn result = %#v", object)
	}
}

func TestInvokePeerStreamEmptyInputRejectsAssistantContent(t *testing.T) {
	stream := newFakeRelayStream()
	for _, chunk := range []*genx.MessageChunk{
		emptyRoute("s1", "text/plain", true),
		assistantText("s1", "unexpected answer", false),
		emptyRoute("s1", "text/plain", false),
		emptyRoute("s1", "audio/opus", true),
		emptyRoute("s1", "audio/opus", false),
	} {
		stream.in <- chunk
	}
	step := giztest.Step{ID: "turn", Client: "peer", PeerStream: &giztest.PeerStreamOperation{Mode: "push-to-talk", EmptyInput: true}}
	_, err := invokePeerStream(context.Background(), nil, func() (peerStream, error) { return stream, nil }, step, nil, 0)
	if err == nil || !strings.Contains(err.Error(), "produced assistant content") {
		t.Fatalf("error = %v, want the empty turn to reject assistant content", err)
	}
}

func TestInvokePeerStreamInputSentCompletesAfterEOS(t *testing.T) {
	stream := newFakeRelayStream()
	oggAudio, packets := testOggOpus(t)
	step := giztest.Step{ID: "turn", Client: "peer", PeerStream: &giztest.PeerStreamOperation{Mode: "push-to-talk", HoldBeforeAudio: "0ms", Completion: "input_sent"}}
	started := time.Now()
	result, err := invokePeerStream(context.Background(), nil, func() (peerStream, error) { return stream, nil }, step, oggAudio, 0)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(started) > 2*time.Second {
		t.Fatal("input_sent waited for output")
	}
	if got := len(stream.pushes); got != len(packets)+4 {
		t.Fatalf("pushed chunks = %d, want control/audio BOS + %d packets + audio/control EOS", got, len(packets))
	}
	var last *genx.MessageChunk
	for len(stream.pushes) > 0 {
		last = <-stream.pushes
	}
	if !last.IsEndOfStream() {
		t.Fatal("input_sent returned before the EOS was pushed")
	}
	object := result.assertion.(map[string]any)
	if object["input_sent"] != true || object["input_packets"] != len(packets) || object["input_ms"] != int64(40) || object["pushed_packets"] != len(packets) || object["audio_bytes"] != 0 {
		t.Fatalf("input_sent result = %#v", object)
	}
	if result.evidence["input_packets"] != len(packets) || result.evidence["input_ms"] != int64(40) {
		t.Fatalf("input_sent evidence = %#v", result.evidence)
	}
}

func TestInvokePeerStreamInputSentRecordsAlreadyArrivedOutput(t *testing.T) {
	stream := newFakeRelayStream()
	oggAudio, packets := testOggOpus(t)
	stream.in <- assistantText("s1", "early", false)
	pushed := make(chan int, 1)
	go func() {
		count := 0
		for {
			select {
			case <-stream.pushes:
				count++
			case <-stream.closed:
				for len(stream.pushes) > 0 {
					<-stream.pushes
					count++
				}
				pushed <- count
				return
			}
		}
	}()
	// Pacing keeps the push loop busy long enough for the reader to deliver
	// the queued assistant text before the last packet is on the wire.
	step := giztest.Step{ID: "turn", Client: "peer", PeerStream: &giztest.PeerStreamOperation{Mode: "realtime", Completion: "input_sent", Pacing: "2ms"}}
	result, err := invokePeerStream(context.Background(), nil, func() (peerStream, error) { return stream, nil }, step, oggAudio, 0)
	if err != nil {
		t.Fatal(err)
	}
	object := result.assertion.(map[string]any)
	if got := <-pushed; got != object["pushed_packets"].(int)+1 {
		t.Fatalf("pushed chunks = %d, want BOS + %v realtime packets without EOS", got, object["pushed_packets"])
	}
	if object["input_packets"] != len(packets) || object["pushed_packets"].(int) <= len(packets) {
		t.Fatalf("realtime input_sent result = %#v", object)
	}
	if texts, _ := object["text"].([]string); len(texts) != 1 || texts[0] != "early" {
		t.Fatalf("already arrived output = %#v", object["text"])
	}
}

// An agent opening that the push-to-talk input interrupts ends with an
// error-free EOS and no audio. It was under way before the input completed, so
// it is not the turn's response and must not fail the required content check.
func TestInvokePeerStreamPushToTalkIgnoresResponseBeforeInputCompletes(t *testing.T) {
	stream := newFakeRelayStream()
	oggAudio, _ := testOggOpus(t)
	for _, chunk := range []*genx.MessageChunk{
		assistantText("opening", "opening line", false),
		{Part: &genx.Blob{MIMEType: "audio/opus"}, Ctrl: &genx.StreamCtrl{StreamID: "opening", Label: "assistant", BeginOfStream: true}},
	} {
		stream.in <- chunk
	}
	go func() {
		for {
			select {
			case chunk := <-stream.pushes:
				if !chunk.IsEndOfStream() {
					continue
				}
				for _, chunk := range []*genx.MessageChunk{
					assistantBlob("opening", nil, true), assistantText("opening", "", true),
					assistantText("reply", "reply line", false), assistantBlob("reply", []byte{1}, false),
					assistantText("reply", "", true), assistantBlob("reply", nil, true),
				} {
					stream.in <- chunk
				}
				return
			case <-stream.closed:
				return
			}
		}
	}()
	// Pacing keeps the push loop busy long enough for the reader to receive
	// the opening before the input EOS is on the wire.
	step := giztest.Step{ID: "turn", Client: "peer", PeerStream: &giztest.PeerStreamOperation{Mode: "push-to-talk", HoldBeforeAudio: "0ms", Pacing: "5ms"}}
	result, err := invokePeerStream(t.Context(), nil, func() (peerStream, error) { return stream, nil }, step, oggAudio, 0)
	if err != nil {
		t.Fatal(err)
	}
	object := result.assertion.(map[string]any)
	if texts, _ := object["text"].([]string); strings.Join(texts, "") != "reply line" {
		t.Fatalf("text = %#v, want only the reply", object["text"])
	}
	if object["audio_bytes"] != 1 || object["text_eos"] != true || object["audio_eos"] != true {
		t.Fatalf("reply result = %#v", object)
	}
}

// An abandoned response ends with an error-free EOS before the reply; its
// text, audio and timings must not be reported as the turn's reply.
func TestInvokePeerStreamReportsOnlyTheKeptResponse(t *testing.T) {
	stream := newFakeRelayStream()
	_, packets := testOggOpus(t)
	for _, chunk := range []*genx.MessageChunk{
		assistantText("abandoned", "partial", false),
		assistantBlob("abandoned", nil, true),
		assistantText("abandoned", "", true),
		assistantText("reply", "answer", false),
		assistantBlob("reply", packets[0], false),
		assistantText("reply", "", true),
		assistantBlob("reply", nil, true),
	} {
		stream.in <- chunk
	}
	close(stream.in)
	result, err := invokePeerStream(t.Context(), nil, func() (peerStream, error) { return stream, nil }, giztest.Step{
		ID: "turn", Client: "peer", PeerStream: &giztest.PeerStreamOperation{Mode: "text"},
	}, "hello", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	object := result.assertion.(map[string]any)
	if texts, _ := object["text"].([]string); strings.Join(texts, "") != "answer" {
		t.Fatalf("text = %#v, want only the reply", object["text"])
	}
	if object["audio_bytes"] != len(packets[0]) {
		t.Fatalf("audio_bytes = %v, want the reply's %d bytes", object["audio_bytes"], len(packets[0]))
	}
	if pacing, _ := object["audio_pacing"].(map[string]any); pacing == nil || pacing["packets"] != 1 {
		t.Fatalf("audio_pacing = %#v, want the reply's packet only", object["audio_pacing"])
	}
	if _, ok := object["audio"].([]byte); !ok {
		t.Fatalf("captured audio missing: %#v", object)
	}
}

func TestPeerStreamCompletionRequiresOneResponse(t *testing.T) {
	for _, tc := range []struct {
		name      string
		chunks    []*genx.MessageChunk
		wantError bool
	}{
		{name: "late previous response", chunks: []*genx.MessageChunk{
			assistantText("old", "", true), assistantBlob("old", nil, true),
			assistantText("current", "translated", false), assistantBlob("current", []byte{1}, false),
			assistantText("current", "", true), assistantBlob("current", nil, true),
		}},
		{name: "different response endings", wantError: true, chunks: []*genx.MessageChunk{
			assistantText("a", "translated", false), assistantBlob("a", []byte{1}, false), assistantText("a", "", true),
			assistantText("b", "next", false), assistantBlob("b", []byte{2}, false), assistantBlob("b", nil, true),
		}},
		{name: "empty response", wantError: true, chunks: []*genx.MessageChunk{
			{Part: genx.Text(""), Ctrl: &genx.StreamCtrl{StreamID: "empty", Label: "assistant", BeginOfStream: true}},
			assistantText("empty", "", true), assistantBlob("empty", nil, true),
		}},
		{name: "abandoned response with error-free EOS before the reply", chunks: []*genx.MessageChunk{
			assistantBlob("abandoned", []byte{1}, false), assistantBlob("abandoned", nil, true),
			{Part: genx.Text(""), Ctrl: &genx.StreamCtrl{StreamID: "abandoned", Label: "assistant", BeginOfStream: true}},
			assistantText("abandoned", "", true),
			assistantText("reply", "answer", false), assistantBlob("reply", []byte{1}, false),
			assistantText("reply", "", true), assistantBlob("reply", nil, true),
		}},
		{name: "only abandoned response", wantError: true, chunks: []*genx.MessageChunk{
			assistantBlob("abandoned", []byte{1}, false), assistantBlob("abandoned", nil, true),
			assistantText("abandoned", "", true),
		}},
		{name: "interrupted incomplete response", chunks: []*genx.MessageChunk{
			assistantText("old", "partial", true),
			{Part: &genx.Blob{MIMEType: "audio/opus"}, Ctrl: &genx.StreamCtrl{StreamID: "old", Label: "assistant", EndOfStream: true, Error: "interrupted"}},
			assistantText("current", "translated", false), assistantBlob("current", []byte{1}, false),
			assistantText("current", "", true), assistantBlob("current", nil, true),
		}},
		{name: "interrupted audio before normal text ending", chunks: []*genx.MessageChunk{
			assistantText("old", "partial", false), assistantBlob("old", []byte{1}, false),
			{Part: &genx.Blob{MIMEType: "audio/opus"}, Ctrl: &genx.StreamCtrl{StreamID: "old", Label: "assistant", EndOfStream: true, Error: "interrupted"}},
			assistantText("old", "", true),
			assistantText("current", "translated", false), assistantBlob("current", []byte{1}, false),
			assistantText("current", "", true), assistantBlob("current", nil, true),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := newFakeRelayStream()
			for _, chunk := range tc.chunks {
				stream.in <- chunk
			}
			close(stream.in)
			result, err := invokePeerStream(t.Context(), nil, func() (peerStream, error) { return stream, nil }, giztest.Step{
				ID: "turn", Client: "peer", PeerStream: &giztest.PeerStreamOperation{Mode: "text"},
			}, "hello", 0)
			if tc.wantError {
				if err == nil {
					t.Fatal("incomplete response passed")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := result.assertion.(map[string]any)["events"]; got != len(tc.chunks) {
				t.Fatalf("completed after %v events, want %d", got, len(tc.chunks))
			}
		})
	}
}

// A stall at a TTS segment boundary hides from the p95 interval: almost every
// interval stays on the 20ms packet clock, so only max_interval_ms and the
// buffer surplus expose the gap that drains a client's jitter buffer.
func TestPeerAudioPacingExposesSegmentBoundaryStall(t *testing.T) {
	var pacing peerAudioPacing
	packet := []byte{0xf8}
	at := time.Unix(1, 0)
	observe := func(count int) {
		for range count {
			pacing.observe(at, [][]byte{packet})
			at = at.Add(20 * time.Millisecond)
		}
	}
	observe(100)
	at = at.Add(2 * time.Second)
	observe(100)

	summary := pacing.summary()
	if summary["packets"] != 200 || summary["audio_ms"] != int64(4000) {
		t.Fatalf("pacing summary = %#v", summary)
	}
	if summary["target_span_ms"] != int64(3980) || summary["receive_span_ms"] != int64(5980) {
		t.Fatalf("pacing spans = %#v", summary)
	}
	if summary["p95_interval_ms"] != float64(20) {
		t.Fatalf("p95 interval = %#v, want the stall to stay out of the p95", summary["p95_interval_ms"])
	}
	if summary["max_interval_ms"] != float64(2020) {
		t.Fatalf("max interval = %#v, want the stall", summary["max_interval_ms"])
	}
	if summary["drift_ms"] != float64(2000) || summary["buffer_surplus_ms"] != float64(-2000) {
		t.Fatalf("pacing drift = %#v", summary)
	}
	// The client holds 500ms before it starts, keeps 480ms of that through the
	// steady stretch, and then hears 1520ms of silence the gap drains it into.
	if summary["underruns"] != 1 || summary["underrun_ms"] != float64(1520) || summary["max_underrun_ms"] != float64(1520) {
		t.Fatalf("pacing underruns = %#v", summary)
	}
	if summary["minimum_buffer_ms"] != float64(-1520) || summary["prebuffer_ms"] != float64(500) {
		t.Fatalf("pacing buffer level = %#v", summary)
	}
}

// A gap the prebuffer covers is inaudible, so it must not be reported as an
// underrun even though it dwarfs the packet clock.
func TestPeerAudioPacingAcceptsGapsTheBufferCovers(t *testing.T) {
	var pacing peerAudioPacing
	packet := []byte{0xf8}
	at := time.Unix(1, 0)
	observe := func(count int) {
		for range count {
			pacing.observe(at, [][]byte{packet})
			at = at.Add(20 * time.Millisecond)
		}
	}
	observe(100)
	at = at.Add(400 * time.Millisecond)
	observe(100)

	summary := pacing.summary()
	if summary["max_interval_ms"] != float64(420) {
		t.Fatalf("max interval = %#v, want the gap", summary["max_interval_ms"])
	}
	if summary["underruns"] != 0 {
		t.Fatalf("gap inside the buffer reported underruns: %#v", summary)
	}
	if summary["minimum_buffer_ms"] != float64(80) {
		t.Fatalf("minimum buffer = %#v, want the 500ms buffer less the 420ms gap", summary["minimum_buffer_ms"])
	}
	if summary["buffer_surplus_ms"] != float64(-400) {
		t.Fatalf("buffer surplus = %#v, want cumulative drift despite continuous playback", summary["buffer_surplus_ms"])
	}
	if _, present := summary["underrun_ms"]; !present {
		t.Fatalf("continuous playback summary lacks underrun_ms: %#v", summary)
	}
}

func TestInvokePeerStreamRealtimeFirstResponseTimesFromSpeechEnd(t *testing.T) {
	// A realtime turn keeps pushing tail silence after the user stops speaking,
	// so the provider normally answers while input is still on the wire. A
	// reader started only once that push finished drained the whole transport
	// backlog at once and stamped every chunk with the same time, collapsing
	// first_text_ms, first_audio_ms and last_event_ms to zero.
	const responseDelay = 100 * time.Millisecond
	stream := newFakeRelayStream()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	speechEnded := make(chan struct{})
	go func() {
		// The turn pushes one begin-of-stream chunk and one speech packet
		// before the tail silence; the user stops speaking at the second push.
		pushed := 0
		for {
			select {
			case <-stream.pushes:
				pushed++
				if pushed == 2 {
					close(speechEnded)
				}
			case <-stream.closed:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		select {
		case <-speechEnded:
		case <-ctx.Done():
			return
		}
		time.Sleep(responseDelay)
		for _, chunk := range []*genx.MessageChunk{
			assistantText("reply", "hello", false),
			assistantBlob("reply", testAudibleOpus(t), false),
		} {
			select {
			case stream.in <- chunk:
			case <-ctx.Done():
				return
			}
		}
	}()
	result, err := invokePeerStream(ctx, nil, func() (peerStream, error) { return stream, nil }, giztest.Step{
		ID: "turn", Client: "peer", PeerStream: &giztest.PeerStreamOperation{
			Mode: "realtime", Completion: "first_response", Pacing: "2ms",
			FirstTextTimeout: "10s", FirstAudioTimeout: "10s",
		},
	}, []byte{0xf8}, 0)
	if err != nil {
		t.Fatalf("realtime first_response turn: %v", err)
	}
	floor := (responseDelay - 10*time.Millisecond).Milliseconds()
	// The tail silence alone paces 4s of audio at 2ms per packet, so a clock
	// that ran from the operation start or the end of the push would land far
	// outside this bound in either direction.
	ceiling := (responseDelay * 3).Milliseconds()
	for _, name := range []string{"first_text_ms", "first_audio_ms", "last_event_ms"} {
		elapsed, ok := result.evidence[name].(int64)
		if !ok {
			t.Fatalf("%s evidence = %#v, want int64", name, result.evidence[name])
		}
		if elapsed < floor || elapsed > ceiling {
			t.Fatalf("%s = %d, want response latency measured from the end of the user's speech in [%d, %d]", name, elapsed, floor, ceiling)
		}
	}
}

func TestInvokePeerStreamRealtimeFirstResponseDeadlineIgnoresTailSilence(t *testing.T) {
	// The realtime tail silence is pushed after the user stops speaking, so a
	// deadline armed once that push finished would let a late response answer
	// inside its timeout. Each case answers after the deadline has passed but
	// while the tail silence is still being paced, and must still be rejected.
	const responseDelay = 250 * time.Millisecond
	textRequired, audioRequired := true, true
	textDisabled, audioDisabled := false, false
	for _, tc := range []struct {
		name     string
		op       giztest.PeerStreamOperation
		response *genx.MessageChunk
		deadline string
	}{
		{
			name: "text only",
			op: giztest.PeerStreamOperation{
				Mode: "realtime", Completion: "first_response", Pacing: "2ms", FirstTextTimeout: "100ms",
				RequireText: &textRequired, RequireAudio: &audioDisabled,
			},
			response: assistantText("reply", "hello", false),
			deadline: "first_text_timeout",
		},
		{
			name: "audio only",
			op: giztest.PeerStreamOperation{
				Mode: "realtime", Completion: "first_response", Pacing: "2ms", FirstAudioTimeout: "100ms",
				RequireText: &textDisabled, RequireAudio: &audioRequired,
			},
			response: assistantBlob("reply", testAudibleOpus(t), false),
			deadline: "first_audio_timeout",
		},
		{
			// The late text is rejected as soon as it is consumed, so the
			// failure names the deadline it actually missed rather than
			// waiting for the audio the turn never receives.
			name: "text late while audio never arrives",
			op: giztest.PeerStreamOperation{
				Mode: "realtime", Completion: "first_response", Pacing: "2ms",
				FirstTextTimeout: "100ms", FirstAudioTimeout: "10s",
				RequireText: &textRequired, RequireAudio: &audioRequired,
			},
			response: assistantText("reply", "hello", false),
			deadline: "first_text_timeout",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := newFakeRelayStream()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			speechEnded := make(chan struct{})
			go func() {
				pushed := 0
				for {
					select {
					case <-stream.pushes:
						pushed++
						if pushed == 2 {
							close(speechEnded)
						}
					case <-stream.closed:
						return
					case <-ctx.Done():
						return
					}
				}
			}()
			go func() {
				select {
				case <-speechEnded:
				case <-ctx.Done():
					return
				}
				// The tail silence paces 4s of audio at 2ms per packet, so this
				// still lands well before the input push completes.
				time.Sleep(responseDelay)
				select {
				case stream.in <- tc.response:
				case <-ctx.Done():
				}
			}()
			op := tc.op
			result, err := invokePeerStream(ctx, nil, func() (peerStream, error) { return stream, nil }, giztest.Step{
				ID: "turn", Client: "peer", PeerStream: &op,
			}, []byte{0xf8}, 0)
			if !errors.Is(err, context.DeadlineExceeded) || result.evidence["deadline"] != tc.deadline || !strings.Contains(err.Error(), "deadline="+tc.deadline) {
				t.Fatalf("late realtime response accepted: result = %#v, error = %v", result, err)
			}
		})
	}
}

func TestInvokePeerStreamFirstResponseTimingsStayNonNegative(t *testing.T) {
	// A PTT response can arrive during the EOS write, before its return starts
	// the latency clock. Realtime can answer while speech is still being paced.
	// Both cases must report non-negative timings for their own response.
	for _, mode := range []string{"push-to-talk", "realtime"} {
		t.Run(mode, func(t *testing.T) {
			stream := newFakeRelayStream()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			pushed := make(chan struct{})
			var pushedOnce sync.Once
			go func() {
				for {
					select {
					case chunk := <-stream.pushes:
						if mode == "realtime" || chunk.IsEndOfStream() {
							pushedOnce.Do(func() { close(pushed) })
						}
					case <-stream.closed:
						return
					case <-ctx.Done():
						return
					}
				}
			}()
			go func() {
				select {
				case <-pushed:
				case <-ctx.Done():
					return
				}
				// PTT answers at commit; realtime answers during the paced input.
				for _, chunk := range []*genx.MessageChunk{
					transcriptText("user-1", "question", false),
					assistantText("reply", "hello", false),
					assistantBlob("reply", testAudibleOpus(t), false),
				} {
					select {
					case stream.in <- chunk:
					case <-ctx.Done():
						return
					}
				}
			}()
			result, err := invokePeerStream(ctx, nil, func() (peerStream, error) { return stream, nil }, giztest.Step{
				ID: "turn", Client: "peer", PeerStream: &giztest.PeerStreamOperation{
					Mode: mode, Completion: "first_response", Pacing: "2ms",
					FirstTextTimeout: "10s", FirstAudioTimeout: "10s",
				},
			}, []byte{0xf8}, 0)
			if err != nil {
				t.Fatalf("%s first_response turn: %v", mode, err)
			}
			for _, name := range []string{"first_transcript_ms", "first_text_ms", "first_audio_ms", "last_event_ms"} {
				elapsed, ok := result.evidence[name].(int64)
				if !ok {
					t.Fatalf("%s evidence = %#v, want int64", name, result.evidence[name])
				}
				if elapsed < 0 {
					t.Fatalf("%s = %d, want a non-negative elapsed time for output that arrived during input", name, elapsed)
				}
			}
		})
	}
}

func TestInvokePeerStreamContinuesRetainedRealtimeSession(t *testing.T) {
	stream := newFakeRelayStream()
	sessions := newPeerStreamSessions()
	t.Cleanup(func() { _ = sessions.Close() })
	openCount := 0
	open := func() (peerStream, error) {
		openCount++
		return stream, nil
	}
	requireAudio := false
	firstStep := giztest.Step{ID: "first", Client: "peer", PeerStream: &giztest.PeerStreamOperation{
		Mode: "realtime", Session: "microphone", KeepOpen: true,
		Completion: "first_response", FirstTextTimeout: "1s", RequireAudio: &requireAudio,
	}}
	firstStreamID := make(chan string, 1)
	go func() {
		for i := range 202 {
			chunk := <-stream.pushes
			if i == 0 {
				firstStreamID <- chunk.Ctrl.StreamID
			}
		}
		stream.in <- assistantText("assistant-1", "ready", false)
	}()
	first, err := invokePeerStreamWithSessions(context.Background(), nil, open, sessions, firstStep, []byte{1}, 0)
	if err != nil {
		t.Fatalf("retain realtime session: %v", err)
	}
	oldID := <-firstStreamID
	if first.evidence["session_retained"] != true || openCount != 1 {
		t.Fatalf("first evidence=%#v open_count=%d", first.evidence, openCount)
	}
	secondStep := giztest.Step{ID: "second", Client: "peer", PeerStream: &giztest.PeerStreamOperation{
		Mode: "realtime", Session: "microphone",
		KeepOpen: true, Completion: "first_response", FirstTextTimeout: "1s", RequireAudio: &requireAudio,
	}}
	secondStreamID := make(chan string, 1)
	go func() {
		for i := range 202 {
			chunk := <-stream.pushes
			if i == 0 {
				secondStreamID <- chunk.Ctrl.StreamID
			}
		}
		stream.in <- assistantText("assistant-2", "ready again", false)
	}()
	second, err := invokePeerStreamWithSessions(context.Background(), nil, open, sessions, secondStep, []byte{1}, 0)
	if err != nil {
		t.Fatalf("re-arm retained realtime session: %v", err)
	}
	newID := <-secondStreamID
	if newID == oldID || openCount != 1 || second.evidence["replacement_bos_sent"] != true || second.evidence["stream_id_changed"] != true || second.evidence["session_connection_reused"] != true || second.evidence["session_retained"] != true {
		t.Fatalf("old_id=%q new_id=%q open_count=%d evidence=%#v", oldID, newID, openCount, second.evidence)
	}
	select {
	case <-stream.closed:
		t.Fatal("re-retained session closed after the second step")
	default:
	}
}

func TestTextInputChunksDeviceFormat(t *testing.T) {
	for _, timestamp := range []string{"zero", "unix_ms"} {
		t.Run(timestamp, func(t *testing.T) {
			before := time.Now().UnixMilli()
			chunks := textInputChunks(&giztest.PeerStreamOperation{TextDone: true, Timestamp: timestamp, Label: "demo-home"}, "demo-2", "完整文字")
			if len(chunks) != 2 {
				t.Fatalf("chunk count = %d", len(chunks))
			}
			bos, done := chunks[0], chunks[1]
			if bos.Part != nil || !bos.IsBeginOfStream() || bos.IsEndOfStream() {
				t.Fatalf("not a pure control BOS: %#v", bos)
			}
			if done.Part != genx.Text("完整文字") || !done.IsEndOfStream() || done.IsBeginOfStream() {
				t.Fatalf("not full TEXT_DONE: %#v", done)
			}
			for _, chunk := range chunks {
				if chunk.Ctrl.StreamID != "demo-2" || chunk.Ctrl.Label != "demo-home" {
					t.Fatalf("route = %#v", chunk.Ctrl)
				}
				if timestamp == "zero" && chunk.Ctrl.Timestamp != 0 {
					t.Fatal("zero timestamp normalized before sending")
				}
				if timestamp == "unix_ms" && (chunk.Ctrl.Timestamp < before || chunk.Ctrl.Timestamp > time.Now().UnixMilli()) {
					t.Fatal("not a Unix millisecond timestamp")
				}
			}
			if bos.Ctrl.Timestamp != done.Ctrl.Timestamp {
				t.Fatal("turn timestamps differ")
			}
		})
	}
}

// A full-duplex provider can reply after accepting EOS but before Push returns.
// Hold that return until the reader has timestamped and queued the whole reply.
func TestInvokePeerStreamPushToTalkReplyDuringEOSPush(t *testing.T) {
	for _, retained := range []bool{false, true} {
		t.Run(fmt.Sprintf("retained=%t", retained), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			stream := &replyDuringEOSStream{
				fakeRelayStream: newFakeRelayStream(),
				openingRead:     make(chan struct{}), replyRead: make(chan struct{}),
			}
			defer stream.Close()
			var session *peerStreamSession
			if retained {
				session = newPeerStreamSession("peer", stream)
				defer session.Close()
				session.startReader()
			}
			audio, _ := testOggOpus(t)
			noAudio := false
			step := giztest.Step{ID: "turn", PeerStream: &giztest.PeerStreamOperation{
				Mode: "push-to-talk", HoldBeforeAudio: "0ms", Pacing: "0ms", IdleTimeout: "50ms", RequireAudio: &noAudio,
			}}
			result, err := invokePeerStreamOnStream(ctx, nil, nil, stream, session, "turn", step, audio, 0, nil)
			if err != nil {
				t.Fatalf("reply received during EOS push was lost: %v; %v", err, result.evidence)
			}
			object := result.assertion.(map[string]any)
			if got := strings.Join(object["text"].([]string), ""); got != "answer" || object["text_eos"] != true {
				t.Fatalf("want only the current complete reply: %#v", object)
			}
		})
	}
}

func TestPeerStreamCountsTwoRepliesOnOneAudioDownlink(t *testing.T) {
	stream := newFakeRelayStream()
	for _, chunk := range []*genx.MessageChunk{
		assistantText("partial-reply", "partial answer", false),
		assistantBlob("partial-reply", testAudibleOpus(t), false),
		assistantText("final-reply", "another answer", false),
		assistantText("final-reply", "", true),
		assistantText("partial-reply", "", true),
		assistantBlob("partial-reply", nil, true),
	} {
		stream.in <- chunk
	}
	step := giztest.Step{PeerStream: &giztest.PeerStreamOperation{Mode: "text"}}
	result, err := invokePeerStream(t.Context(), nil, func() (peerStream, error) { return stream, nil }, step, "question", 0)
	if err != nil {
		t.Fatal(err)
	}
	object := result.assertion.(map[string]any)
	if object["response_count"] != 2 || result.evidence["response_count"] != 2 {
		t.Fatalf("two replies were hidden by the single downlink: %v, %v", object, result.evidence)
	}
}

type postEOSDiagnosticStream struct {
	*fakeRelayStream
	ignored atomic.Uint64
}

func (s *postEOSDiagnosticStream) IgnoredPostEOSAudioPackets() uint64 {
	return s.ignored.Load()
}

func (s *postEOSDiagnosticStream) Next() (*genx.MessageChunk, error) {
	chunk, err := s.fakeRelayStream.Next()
	if chunk != nil && chunk.IsEndOfStream() {
		mediaType, _ := chunk.MIMEType()
		if relayOpusMIME(mediaType) {
			// The SDK reports raw packets it already discarded. They are absent
			// from the logical stream the Giztest consumer receives.
			s.ignored.Add(2)
		}
	}
	return chunk, err
}

func TestPeerStreamAcceptsIgnoredPostEOSAudio(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	stream := &postEOSDiagnosticStream{fakeRelayStream: newFakeRelayStream()}
	bos := assistantBlob("reply", nil, false)
	bos.Ctrl.BeginOfStream = true
	payload := testAudibleOpus(t)
	for _, chunk := range []*genx.MessageChunk{
		bos,
		assistantText("reply", "answer", false),
		assistantBlob("reply", payload, false),
		assistantBlob("reply", nil, true),
		assistantBlob("reply", payload, false),
		assistantText("reply", "", true),
	} {
		stream.in <- chunk
	}
	var played [][]byte
	step := giztest.Step{PeerStream: &giztest.PeerStreamOperation{Mode: "text"}}
	result, err := invokePeerStream(ctx, nil, func() (peerStream, error) { return stream, nil }, step, "question", 1024*1024,
		func(_, role string, blob *genx.Blob, end bool) error {
			packet := observedAudioBytes(blob)
			if role == "assistant" && len(packet) > 0 {
				played = append(played, bytes.Clone(packet))
			}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	object := result.assertion.(map[string]any)
	integrity := object["audio_integrity"].(map[string]any)
	if object["response_count"] != 1 || object["audio_bytes"] != len(payload) || object["events"] != 5 {
		t.Fatalf("late payload changed the reply: %v", object)
	}
	if integrity["violations"] != 0 || integrity["ignored_post_eos_packets"] != json.Number("3") {
		t.Fatalf("ignored packets failed functional acceptance: %v", integrity)
	}
	if number, ok := giztest.NumericTarget(integrity["ignored_post_eos_packets"]); !ok || number != 3 {
		t.Fatal("ignored-packet count cannot be used by numeric assertions")
	}
	if len(played) != 1 || !bytes.Equal(played[0], payload) {
		t.Fatalf("late payload reached playback: %d packets", len(played))
	}
	if _, ok := integrity["sha256"]; !ok {
		t.Fatal("assertion digest was removed while building evidence")
	}
	if result.evidence["audio_integrity"].(map[string]any)["ignored_post_eos_packets"] != json.Number("3") {
		t.Fatal("ignored packet evidence was lost")
	}
}

func TestPeerStreamObservesReplyAfterFirstTerminal(t *testing.T) {
	for _, lateError := range []bool{false, true} {
		t.Run(fmt.Sprintf("late_error=%t", lateError), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			stream := &delayedReplyStream{fakeRelayStream: newFakeRelayStream(), firstDone: make(chan struct{})}
			for _, chunk := range []*genx.MessageChunk{
				assistantText("first", "first answer", false),
				assistantBlob("first", testAudibleOpus(t), false),
				assistantText("first", "", true),
				assistantBlob("first", nil, true),
			} {
				stream.in <- chunk
			}
			providerDone := make(chan struct{})
			go func() {
				defer close(providerDone)
				select {
				case <-stream.firstDone:
				case <-ctx.Done():
					return
				}
				if err := waitPeerInput(ctx, 30*time.Millisecond); err != nil {
					return
				}
				chunks := []*genx.MessageChunk{assistantText("second", "late answer", false), assistantText("second", "", true)}
				if lateError {
					chunks[1].Ctrl.Error = "late provider failure"
				}
				for _, chunk := range chunks {
					select {
					case stream.in <- chunk:
					case <-ctx.Done():
						return
					}
				}
			}()
			defer func() { cancel(); <-providerDone }()
			step := giztest.Step{PeerStream: &giztest.PeerStreamOperation{Mode: "text", IdleTimeout: "10ms"}}
			result, err := invokePeerStream(ctx, nil, func() (peerStream, error) { return stream, nil }, step, "question", 0)
			if lateError {
				if err == nil || !strings.Contains(err.Error(), "late provider failure") {
					t.Fatalf("late terminal error was lost: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			object := result.assertion.(map[string]any)
			if object["response_count"] != 2 || result.evidence["response_count"] != 2 || object["reply"] != "first answerlate answer" {
				t.Fatalf("late reply was omitted: result=%v evidence=%v", object, result.evidence)
			}
		})
	}
}

func TestPeerStreamReplyObservationHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	stream := newFakeRelayStream()
	stream.in <- assistantText("first", "answer", false)
	stream.in <- assistantText("first", "", true)
	noAudio := false
	step := giztest.Step{PeerStream: &giztest.PeerStreamOperation{Mode: "text", RequireAudio: &noAudio, ReplyObservation: "1s"}}
	_, err := invokePeerStream(ctx, nil, func() (peerStream, error) { return stream, nil }, step, "question", 0)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("observation ignored cancellation: %v", err)
	}
}

func TestPeerStreamReplyObservationRetainsRearm(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	stream := newFakeRelayStream()
	session := newPeerStreamSession("peer", stream)
	defer session.Close()
	session.startReader()
	stream.in <- assistantText("first", "answer", false)
	stream.in <- assistantText("first", "", true)
	rearm := assistantText("next", "", true)
	rearm.Ctrl.ErrorCode, rearm.Ctrl.Error = "INPUT_ROUTE_RELOADED", "input route reloaded"
	stream.in <- rearm
	noAudio := false
	step := giztest.Step{PeerStream: &giztest.PeerStreamOperation{Mode: "text", RequireAudio: &noAudio, ReplyObservation: "50ms"}}
	_, err := invokePeerStreamOnStream(ctx, nil, nil, stream, session, "turn", step, "question", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-session.next:
		if result.chunk != rearm {
			t.Fatalf("observation lost the next consumer's re-arm: %+v", result.chunk)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestPeerStreamReplyObservationFailsLateSessionErrors(t *testing.T) {
	for _, label := range []string{"transcript", "control"} {
		for _, eos := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/eos=%t", label, eos), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				stream := newFakeRelayStream()
				session := newPeerStreamSession("peer", stream)
				defer session.Close()
				session.startReader()
				stream.in <- assistantText("first", "answer", false)
				stream.in <- assistantText("first", "", true)
				stream.in <- &genx.MessageChunk{Ctrl: &genx.StreamCtrl{StreamID: "speech", Label: label, Error: "late ASR failure", EndOfStream: eos}}
				noAudio := false
				step := giztest.Step{PeerStream: &giztest.PeerStreamOperation{Mode: "text", RequireAudio: &noAudio, ReplyObservation: "50ms"}}
				_, err := invokePeerStreamOnStream(ctx, nil, nil, stream, session, "turn", step, "question", 0, nil)
				if err == nil || !strings.Contains(err.Error(), "late ASR failure") {
					t.Fatalf("late %s error was deferred: %v", label, err)
				}
			})
		}
	}
}

type delayedReplyStream struct {
	*fakeRelayStream
	firstDone chan struct{}
}

func (s *delayedReplyStream) Next() (*genx.MessageChunk, error) {
	chunk, err := s.fakeRelayStream.Next()
	if chunk != nil && chunk.Ctrl.StreamID == "first" && chunk.IsEndOfStream() {
		if mimeType, _ := chunk.MIMEType(); relayOpusMIME(mimeType) {
			close(s.firstDone)
		}
	}
	return chunk, err
}

type replyDuringEOSStream struct {
	*fakeRelayStream
	openingRead chan struct{}
	replyRead   chan struct{}
	reads       int // owned by the sole reader goroutine
}

func (s *replyDuringEOSStream) Next() (*genx.MessageChunk, error) {
	// The previous Next has returned and readPeerStream has recorded its
	// receipt by the time it asks for another chunk.
	switch s.reads {
	case 1:
		close(s.openingRead)
	case 4:
		close(s.replyRead)
	}
	chunk, err := s.fakeRelayStream.Next()
	s.reads++
	return chunk, err
}

func (s *replyDuringEOSStream) Push(ctx context.Context, chunk *genx.MessageChunk) error {
	var read <-chan struct{}
	if chunk.IsBeginOfStream() && chunk.Part == nil {
		s.in <- assistantText("opening", "old opening", false)
		read = s.openingRead
	}
	if chunk.IsEndOfStream() && chunk.Part != nil {
		s.in <- assistantText("opening", "", true)
		s.in <- assistantText("reply", "answer", false)
		s.in <- assistantText("reply", "", true)
		read = s.replyRead
	}
	if read != nil {
		select {
		case <-read:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func TestPeerStreamTranscriptAndReplySeparateRoutes(t *testing.T) {
	record := func(label, streamID, text string, interim bool) peerStreamOutputRecord {
		return peerStreamOutputRecord{label: label, streamID: streamID, chunk: &genx.MessageChunk{
			Part: genx.Text(text), Ctrl: &genx.StreamCtrl{StreamID: streamID, Label: label, TextInterim: interim},
		}}
	}
	records := []peerStreamOutputRecord{
		record("transcript", "speech", "三加", true),
		record("transcript", "speech", "三加五", false),
		record("assistant", "abandoned", "partial", false),
		record("assistant", "reply", "等于", false),
		{label: "assistant", streamID: "reply", chunk: &genx.MessageChunk{Part: &genx.Blob{MIMEType: "audio/opus", Data: []byte{1}}}},
		record("assistant", "reply", "八", false),
	}
	transcript, reply := peerStreamTranscriptAndReply(records, map[string]bool{"abandoned": true})
	if transcript != "三加五" || reply != "等于八" {
		t.Fatalf("transcript=%q reply=%q", transcript, reply)
	}
}

func TestCancelInputSendsBareControlCancelEOSAndObservesQuietWindow(t *testing.T) {
	var ogg bytes.Buffer
	if err := codecconv.OpusPacketsToOgg(&ogg, 16000, 1, testAudibleOpusPackets(t, 2)); err != nil {
		t.Fatal(err)
	}
	audio := ogg.Bytes()

	t.Run("accepts_canceled_transcript_eos_and_quiet_window", func(t *testing.T) {
		stream := newFakeRelayStream()
		var pushed []*genx.MessageChunk
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range 5 {
				pushed = append(pushed, <-stream.pushes)
			}
			id := pushed[0].Ctrl.StreamID
			// Echo expected canceled transcript EOS for the canceled turn.
			stream.in <- &genx.MessageChunk{
				Role: genx.RoleUser,
				Part: genx.Text(""),
				Ctrl: &genx.StreamCtrl{StreamID: id, Label: "transcript", BeginOfStream: true, EndOfStream: true, ErrorCode: "canceled", Error: "canceled"},
			}
		}()
		step := giztest.Step{
			ID:     "cancel",
			Client: "peer",
			PeerStream: &giztest.PeerStreamOperation{
				Mode:            "push-to-talk",
				CancelInput:     true,
				HoldBeforeAudio: "0ms",
				IdleTimeout:     "80ms",
			},
		}
		res, err := invokePeerStreamOnStream(t.Context(), nil, nil, stream, nil, "", step, audio, 0, nil)
		<-done
		if err != nil {
			t.Fatalf("cancel_input turn failed: %v", err)
		}
		if len(pushed) != 5 {
			t.Fatalf("pushed %d chunks, want 5 (ctrl BOS, audio BOS, 2 audio packets, bare cancel EOS)", len(pushed))
		}
		last := pushed[len(pushed)-1]
		if last.Part != nil || !last.IsEndOfStream() || last.Ctrl == nil || last.Ctrl.ErrorCode != "canceled" || last.Ctrl.Error != "canceled" {
			t.Fatalf("final chunk = %#v, want bare control cancel EOS", last)
		}
		if obj, _ := res.assertion.(map[string]any); obj["response_count"] != 0 {
			t.Fatalf("response_count = %v, want 0", obj["response_count"])
		}
	})

	t.Run("rejects_unexpected_terminal_error_during_quiet_window", func(t *testing.T) {
		stream := newFakeRelayStream()
		go func() {
			var first *genx.MessageChunk
			for i := range 5 {
				c := <-stream.pushes
				if i == 0 {
					first = c
				}
			}
			stream.in <- &genx.MessageChunk{
				Role: genx.RoleModel,
				Ctrl: &genx.StreamCtrl{StreamID: first.Ctrl.StreamID, Label: "assistant", EndOfStream: true, ErrorCode: "AGENT_OUTPUT_ERROR", Error: "code=45000081"},
			}
		}()
		step := giztest.Step{
			ID:     "cancel",
			Client: "peer",
			PeerStream: &giztest.PeerStreamOperation{
				Mode:            "push-to-talk",
				CancelInput:     true,
				HoldBeforeAudio: "0ms",
				IdleTimeout:     "120ms",
			},
		}
		if _, err := invokePeerStreamOnStream(t.Context(), nil, nil, stream, nil, "", step, audio, 0, nil); err == nil || !strings.Contains(err.Error(), "AGENT_OUTPUT_ERROR") {
			t.Fatalf("expected AGENT_OUTPUT_ERROR failure, got %v", err)
		}
	})

	t.Run("rejects_conflicting_error_fields_on_canceled_transcript_echo", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			code string
			msg  string
		}{
			{name: "unexpected_code_with_canceled_message", code: "AGENT_OUTPUT_ERROR", msg: "canceled"},
			{name: "canceled_code_with_unexpected_message", code: "canceled", msg: "code=45000081"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				stream := newFakeRelayStream()
				go func() {
					var first *genx.MessageChunk
					for i := range 5 {
						c := <-stream.pushes
						if i == 0 {
							first = c
						}
					}
					stream.in <- &genx.MessageChunk{
						Role: genx.RoleUser,
						Part: genx.Text(""),
						Ctrl: &genx.StreamCtrl{
							StreamID:      first.Ctrl.StreamID,
							Label:         "transcript",
							BeginOfStream: true,
							EndOfStream:   true,
							ErrorCode:     tc.code,
							Error:         tc.msg,
						},
					}
				}()
				step := giztest.Step{
					ID:     "cancel",
					Client: "peer",
					PeerStream: &giztest.PeerStreamOperation{
						Mode:            "push-to-talk",
						CancelInput:     true,
						HoldBeforeAudio: "0ms",
						IdleTimeout:     "80ms",
					},
				}
				if _, err := invokePeerStreamOnStream(t.Context(), nil, nil, stream, nil, "", step, audio, 0, nil); err == nil {
					t.Fatalf("accepted conflicting transcript echo code=%q msg=%q", tc.code, tc.msg)
				}
			})
		}
	})

	t.Run("keeps_observing_quiet_window_after_empty_assistant_eos", func(t *testing.T) {
		stream := newFakeRelayStream()
		go func() {
			for range 5 {
				<-stream.pushes
			}
			// Emit an empty assistant BOS followed by a route-wide EOS; cancel_input
			// must continue waiting through the quiet window and catch the delayed output.
			stream.in <- &genx.MessageChunk{
				Role: genx.RoleModel,
				Part: genx.Text(""),
				Ctrl: &genx.StreamCtrl{StreamID: "empty-reply", Label: "assistant", BeginOfStream: true},
			}
			stream.in <- &genx.MessageChunk{
				Role: genx.RoleModel,
				Ctrl: &genx.StreamCtrl{StreamID: "empty-reply", Label: "assistant", EndOfStream: true},
			}
			time.Sleep(30 * time.Millisecond)
			stream.in <- assistantText("late-reply", "unexpected content", false)
		}()
		step := giztest.Step{
			ID:     "cancel",
			Client: "peer",
			PeerStream: &giztest.PeerStreamOperation{
				Mode:            "push-to-talk",
				CancelInput:     true,
				HoldBeforeAudio: "0ms",
				IdleTimeout:     "120ms",
			},
		}
		if _, err := invokePeerStreamOnStream(t.Context(), nil, nil, stream, nil, "", step, audio, 0, nil); err == nil || !strings.Contains(err.Error(), "canceled turn produced assistant content") {
			t.Fatalf("expected delayed unexpected assistant content failure, got %v", err)
		}
	})
}
