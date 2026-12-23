package doubaoasr

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GizClaw/doubao-speech-go"
	"github.com/GizClaw/gizclaw-go/pkgs/genx"
)

func packetWaitTimeoutError() error {
	return &doubaospeech.Error{
		Code:      doubaoASRPacketWaitTimeout,
		Message:   "Timed out waiting for the next audio packet. The session has ended.",
		ReqID:     "asr-timeout",
		ConnectID: "asr-timeout",
	}
}

func TestBareControlCancelEOSClosesActiveSessionAndPreservesErrorCode(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	first, second := newRecoveryProvider(), newRecoveryProvider()
	providers := []*recoveryProvider{first, second}
	var opens atomic.Int32
	transformer := newTransformer(Config{EmitInterim: false, RealtimePacing: new(false), ChunkSize: 4})
	transformer.newSession = func(context.Context, doubaoASRSessionConfig) (doubaoASRSession, error) {
		index := int(opens.Add(1)) - 1
		if index >= len(providers) {
			return nil, errors.New("unexpected provider open")
		}
		return providers[index], nil
	}

	input := newBufferStream(16)
	output, err := transformer.Transform(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()

	pushRecoveryAudio(t, input, "demo-1", []byte{1, 2, 3, 4}, true, false)
	awaitRecovery(t, first.sent)

	// Send bare control cancel EOS directly to doubaoasr (defense in depth).
	if err := input.Push(&genx.MessageChunk{
		Role: genx.RoleUser,
		Ctrl: &genx.StreamCtrl{StreamID: "demo-1", EndOfStream: true, ErrorCode: "canceled", Error: "canceled"},
	}); err != nil {
		t.Fatal(err)
	}

	awaitRecovery(t, first.closed)
	chunks, _ := readRecoveryTranscript(t, output)
	var transcriptEOS, historyEOS *genx.MessageChunk
	for _, chunk := range chunks {
		if chunk.Ctrl == nil || !chunk.IsEndOfStream() {
			continue
		}
		switch chunk.Ctrl.Label {
		case "transcript":
			transcriptEOS = chunk
		case genx.HistoryUserAudioLabel:
			historyEOS = chunk
		}
	}
	if transcriptEOS == nil || transcriptEOS.Ctrl.StreamID != "demo-1" || transcriptEOS.Ctrl.Error != "canceled" || transcriptEOS.Ctrl.ErrorCode != "canceled" {
		t.Fatalf("transcript cancel EOS = %#v", transcriptEOS)
	}
	if historyEOS == nil || historyEOS.Ctrl.StreamID != "demo-1" || historyEOS.Ctrl.Error != "canceled" || historyEOS.Ctrl.ErrorCode != "canceled" {
		t.Fatalf("history cancel EOS = %#v", historyEOS)
	}

	// Follow-up turn succeeds on a fresh session.
	pushRecoveryAudio(t, input, "demo-2", []byte{5, 6, 7, 8}, true, false)
	awaitRecovery(t, second.sent)
	pushRecoveryAudio(t, input, "demo-2", nil, false, true)
	if last := awaitRecovery(t, second.sent); !last.isLast {
		t.Fatalf("expected final packet on second session, got %+v", last)
	}
	second.events <- asrResult{value: recoveryResult("second turn", 0, 100)}
	close(second.events)
	_, text := readRecoveryTranscript(t, output)
	if text != "second turn" {
		t.Fatalf("second turn transcript = %q, want %q", text, "second turn")
	}
	if opens.Load() != 2 {
		t.Fatalf("provider opens = %d, want 2", opens.Load())
	}
}

func TestRealtimePacketWaitTimeoutWithOpenInterimRecoversCleanly(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	first, second := newRecoveryProvider(), newRecoveryProvider()
	providers := []*recoveryProvider{first, second}
	var opens atomic.Int32
	transformer := newTransformer(Config{EmitInterim: true, RealtimePacing: new(false), ChunkSize: 4})
	transformer.newSession = func(context.Context, doubaoASRSessionConfig) (doubaoASRSession, error) {
		index := int(opens.Add(1)) - 1
		if index >= len(providers) {
			return nil, errors.New("unexpected provider open")
		}
		return providers[index], nil
	}

	input := newBufferStream(16)
	output, err := transformer.Transform(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()

	// Session 1 emits interim text and then hits Doubao 45000081 during pause.
	pushRecoveryAudio(t, input, "demo-1", []byte{1, 2, 3, 4}, true, false)
	awaitRecovery(t, first.sent)
	first.events <- asrResult{value: &doubaospeech.ASRV2Result{
		Text: "please",
		Utterances: []doubaospeech.ASRV2Utterance{
			{Text: "please", StartTime: 0, EndTime: 300, Definite: false},
		},
	}}
	first.events <- asrResult{err: packetWaitTimeoutError()}

	chunks, _ := readRecoveryTranscript(t, output)
	var firstEOS *genx.MessageChunk
	for _, chunk := range chunks {
		if chunk.Ctrl != nil && chunk.Ctrl.Label == "transcript" && chunk.IsEndOfStream() {
			firstEOS = chunk
		}
	}
	if firstEOS == nil || firstEOS.Ctrl.StreamID != "demo-1" || firstEOS.Ctrl.Error != "interrupted" {
		t.Fatalf("interim timeout EOS = %#v, want demo-1 interrupted", firstEOS)
	}

	// Resuming audio on the SAME demo-1 stream reopens ASR on segment 2 ("demo-1:asr:2").
	pushRecoveryAudio(t, input, "demo-1", []byte{5, 6, 7, 8}, false, false)
	awaitRecovery(t, second.sent)
	pushRecoveryAudio(t, input, "demo-1", nil, false, true)
	if last := awaitRecovery(t, second.sent); !last.isLast {
		t.Fatalf("expected final packet on second session, got %+v", last)
	}
	second.events <- asrResult{value: recoveryResult("hello world", 0, 400)}
	close(second.events)

	chunks2, text2 := readRecoveryTranscript(t, output)
	if text2 != "hello world" {
		t.Fatalf("resumed transcript = %q, want %q", text2, "hello world")
	}
	var secondEOS *genx.MessageChunk
	for _, chunk := range chunks2 {
		if chunk.Ctrl != nil && chunk.Ctrl.Label == "transcript" && chunk.IsEndOfStream() {
			secondEOS = chunk
		}
	}
	if secondEOS == nil || secondEOS.Ctrl.StreamID != "demo-1:asr:2" || secondEOS.Ctrl.Error != "" {
		t.Fatalf("resumed EOS = %#v, want clean demo-1:asr:2", secondEOS)
	}
	if opens.Load() != 2 {
		t.Fatalf("provider opens = %d, want 2", opens.Load())
	}
}

func TestPTTPacketWaitTimeoutPreservesOuterStreamAndCommittedTranscript(t *testing.T) {
	t.Run("late_audio_eos_after_committed_text", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		first, second := newRecoveryProvider(), newRecoveryProvider()
		providers := []*recoveryProvider{first, second}
		var opens atomic.Int32
		transformer := newTransformer(Config{EmitInterim: false, RealtimePacing: new(false), ChunkSize: 4})
		transformer.newSession = func(context.Context, doubaoASRSessionConfig) (doubaoASRSession, error) {
			index := int(opens.Add(1)) - 1
			if index >= len(providers) {
				return nil, errors.New("unexpected provider open")
			}
			return providers[index], nil
		}

		input := newBufferStream(16)
		output, err := transformer.Transform(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		defer output.Close()

		pushRecoveryAudio(t, input, "demo-1", []byte{1, 2, 3, 4}, true, false)
		awaitRecovery(t, first.sent)
		first.events <- asrResult{value: recoveryResult("hello", 0, 200)}
		first.events <- asrResult{err: packetWaitTimeoutError()}
		// Wait until first provider is closed/done, then send late audio EOS.
		awaitRecovery(t, first.closed)
		pushRecoveryAudio(t, input, "demo-1", nil, false, true)

		chunks, text := readRecoveryTranscript(t, output)
		if text != "hello" {
			t.Fatalf("demo-1 text = %q, want %q", text, "hello")
		}
		bosCount := 0
		for _, chunk := range chunks {
			if chunk.Ctrl != nil && chunk.Ctrl.Label == "transcript" {
				if chunk.IsBeginOfStream() {
					bosCount++
				}
				if chunk.IsEndOfStream() && chunk.Ctrl.Error != "" {
					t.Fatalf("demo-1 transcript EOS had error: %#v", chunk.Ctrl)
				}
			}
		}
		if bosCount != 1 {
			t.Fatalf("demo-1 transcript BOS count = %d, want 1", bosCount)
		}

		// Follow-up turn succeeds on the same outer stream.
		pushRecoveryAudio(t, input, "demo-2", []byte{5, 6, 7, 8}, true, false)
		awaitRecovery(t, second.sent)
		pushRecoveryAudio(t, input, "demo-2", nil, false, true)
		if last := awaitRecovery(t, second.sent); !last.isLast {
			t.Fatalf("expected final packet on second session, got %+v", last)
		}
		second.events <- asrResult{value: recoveryResult("next", 0, 100)}
		close(second.events)
		_, text2 := readRecoveryTranscript(t, output)
		if text2 != "next" {
			t.Fatalf("demo-2 text = %q, want %q", text2, "next")
		}
	})

	t.Run("more_audio_same_stream_reopens_without_duplicate_bos", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		first, second := newRecoveryProvider(), newRecoveryProvider()
		var sendCalls atomic.Int32
		first.send = func(_ context.Context, _ []byte, _ bool) error {
			if sendCalls.Add(1) == 2 {
				return packetWaitTimeoutError()
			}
			return nil
		}
		providers := []*recoveryProvider{first, second}
		var opens atomic.Int32
		transformer := newTransformer(Config{EmitInterim: false, RealtimePacing: new(false), ChunkSize: 4})
		transformer.newSession = func(context.Context, doubaoASRSessionConfig) (doubaoASRSession, error) {
			index := int(opens.Add(1)) - 1
			if index >= len(providers) {
				return nil, errors.New("unexpected provider open")
			}
			return providers[index], nil
		}

		input := newBufferStream(16)
		output, err := transformer.Transform(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		defer output.Close()

		pushRecoveryAudio(t, input, "demo-1", []byte{1, 2, 3, 4}, true, false)
		awaitRecovery(t, first.sent)
		first.events <- asrResult{value: recoveryResult("hello", 0, 200)}
		// Wait until first transcript text has been emitted so activeTranscriptBegan is observed.
		bosSeen := false
		for !bosSeen {
			chunk, err := output.Next()
			if err != nil {
				t.Fatalf("Next(first text): %v", err)
			}
			if chunk.Ctrl != nil && chunk.Ctrl.Label == "transcript" && chunk.IsBeginOfStream() {
				bosSeen = true
			}
		}

		// Second audio packet hits 45000081 on SendAudio and triggers reopen on same demo-1 stream.
		pushRecoveryAudio(t, input, "demo-1", []byte{5, 6, 7, 8}, false, false)
		awaitRecovery(t, second.sent)
		pushRecoveryAudio(t, input, "demo-1", nil, false, true)
		if last := awaitRecovery(t, second.sent); !last.isLast {
			t.Fatalf("expected final packet on second session, got %+v", last)
		}
		second.events <- asrResult{value: recoveryResult("world", 0, 200)}
		close(second.events)

		chunks, text := readRecoveryTranscript(t, output)
		if text != "world" {
			t.Fatalf("continued demo-1 text = %q, want %q", text, "world")
		}
		for _, chunk := range chunks {
			if chunk.Ctrl != nil && chunk.Ctrl.Label == "transcript" {
				if chunk.IsBeginOfStream() {
					t.Fatalf("reopened PTT session emitted duplicate transcript BOS: %#v", chunk)
				}
				if chunk.IsEndOfStream() && chunk.Ctrl.Error != "" {
					t.Fatalf("continued demo-1 EOS had error: %#v", chunk.Ctrl)
				}
			}
		}
		if opens.Load() != 2 {
			t.Fatalf("provider opens = %d, want 2", opens.Load())
		}
	})

	t.Run("replacement_bos_after_timeout_interrupts_cleanly", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		first, second := newRecoveryProvider(), newRecoveryProvider()
		providers := []*recoveryProvider{first, second}
		var opens atomic.Int32
		transformer := newTransformer(Config{EmitInterim: false, RealtimePacing: new(false), ChunkSize: 4})
		transformer.newSession = func(context.Context, doubaoASRSessionConfig) (doubaoASRSession, error) {
			index := int(opens.Add(1)) - 1
			if index >= len(providers) {
				return nil, errors.New("unexpected provider open")
			}
			return providers[index], nil
		}

		input := newBufferStream(16)
		output, err := transformer.Transform(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		defer output.Close()

		pushRecoveryAudio(t, input, "demo-1", []byte{1, 2, 3, 4}, true, false)
		awaitRecovery(t, first.sent)
		first.events <- asrResult{value: recoveryResult("stale", 0, 200)}
		first.events <- asrResult{err: packetWaitTimeoutError()}
		awaitRecovery(t, first.closed)

		// Replacement BOS interrupts demo-1 cleanly and starts demo-2.
		pushRecoveryAudio(t, input, "demo-2", []byte{5, 6, 7, 8}, true, false)
		awaitRecovery(t, second.sent)
		chunks1, _ := readRecoveryTranscript(t, output)
		var interruptedEOS *genx.MessageChunk
		for _, chunk := range chunks1 {
			if chunk.Ctrl != nil && chunk.Ctrl.Label == "transcript" && chunk.IsEndOfStream() {
				interruptedEOS = chunk
			}
		}
		if interruptedEOS == nil || interruptedEOS.Ctrl.StreamID != "demo-1" || interruptedEOS.Ctrl.Error != "interrupted" {
			t.Fatalf("interrupted demo-1 EOS = %#v", interruptedEOS)
		}

		pushRecoveryAudio(t, input, "demo-2", nil, false, true)
		if last := awaitRecovery(t, second.sent); !last.isLast {
			t.Fatalf("expected final packet on second session, got %+v", last)
		}
		second.events <- asrResult{value: recoveryResult("fresh", 0, 200)}
		close(second.events)
		_, text2 := readRecoveryTranscript(t, output)
		if text2 != "fresh" {
			t.Fatalf("demo-2 text = %q, want %q", text2, "fresh")
		}
	})
}

func TestSendWithTimeoutReopenStartupFailureDoesNotPanic(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	first := newRecoveryProvider()
	var sendCalls atomic.Int32
	first.send = func(_ context.Context, _ []byte, _ bool) error {
		if sendCalls.Add(1) == 2 {
			return packetWaitTimeoutError()
		}
		return nil
	}
	wantErr := errors.New("reopen dial failed")
	var opens atomic.Int32
	transformer := newTransformer(Config{EmitInterim: false, RealtimePacing: new(false), ChunkSize: 4})
	transformer.newSession = func(context.Context, doubaoASRSessionConfig) (doubaoASRSession, error) {
		if opens.Add(1) == 1 {
			return first, nil
		}
		return nil, wantErr
	}

	input := newBufferStream(16)
	output, err := transformer.Transform(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()

	pushRecoveryAudio(t, input, "demo-1", []byte{1, 2, 3, 4}, true, false)
	awaitRecovery(t, first.sent)
	pushRecoveryAudio(t, input, "demo-1", []byte{5, 6, 7, 8}, false, false)

	for {
		_, err := output.Next()
		if err != nil {
			if !errors.Is(err, wantErr) {
				t.Fatalf("output error = %v, want %v", err, wantErr)
			}
			return
		}
	}
}
