package doubaorealtime

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/genx"
)

func TestPTTASRFinalizationBoundaries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var wait pttASRWait
		closed := make(chan struct{})
		closeSession := func() { close(closed) }

		wait.begin(1)
		time.Sleep(2 * pttASRFinalizationTimeout)
		if generation := wait.finish(); generation != 1 {
			t.Fatalf("ASREnded during EndASR write matched generation %d", generation)
		}
		wait.sent(1, pttASRFinalizationTimeout, closeSession)
		wait.begin(2)
		wait.sent(2, pttASRFinalizationTimeout, closeSession)
		time.Sleep(pttASRFinalizationTimeout / 2)
		if generation := wait.finish(); generation != 2 {
			t.Fatalf("timely ASREnded matched generation %d", generation)
		}
		time.Sleep(2 * pttASRFinalizationTimeout)
		if timeout := wait.stop(); timeout != nil {
			t.Fatalf("finalized turn expired: %v", timeout)
		}

		wait.begin(3)
		wait.sent(3, pttASRFinalizationTimeout, closeSession)
		if generation := wait.pending(0); generation != 3 {
			t.Fatalf("pending generation = %d", generation)
		}
		<-closed
		if generation := wait.finish(); generation != 0 {
			t.Fatalf("late ASREnded finalized expired generation %d", generation)
		}
		if timeout := wait.stop(); timeout == nil || time.Since(timeout.sentAt) != pttASRFinalizationTimeout {
			t.Fatalf("expected the submitted turn to expire at its deadline, got %v", timeout)
		}
	})
}

func TestPTTASRWaitStopsWithSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var wait pttASRWait
		closed := make(chan struct{})
		wait.begin(1)
		wait.sent(1, pttASRFinalizationTimeout, func() { close(closed) })
		wait.stop()
		time.Sleep(2 * pttASRFinalizationTimeout)
		select {
		case <-closed:
			t.Fatal("timer closed session after teardown")
		default:
		}
	})
}

func TestPTTASRTimeoutAfterInputEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		endASR := make(chan struct{})
		session := &fakeTransformerSession{endASR: endASR, blockAfterEvents: make(chan struct{})}
		opener := &fakeTransformerOpener{results: []fakeTransformerOpenResult{{session: session}}}
		transformer := newTransformer(nil, withDoubaoRealtimeOpener(opener), withMode(ModePushToTalk), withInputFormat("pcm"), withInputTranscode(false))
		transformer.textOutput = true
		input := newBufferStream(16)
		output, err := transformer.transform(t.Context(), input)
		if err != nil {
			t.Fatal(err)
		}
		defer output.Close()
		pushPTTTestTurn(t, input, "last-turn", 1)
		<-endASR
		if err := input.Close(); err != nil {
			t.Fatal(err)
		}
		var transcriptErrors, assistantErrors int
		for _, chunk := range drainRealtimeTestOutput(t, output) {
			if chunk.Ctrl == nil || !chunk.Ctrl.EndOfStream || chunk.Ctrl.ErrorCode == "" {
				continue
			}
			if chunk.Ctrl.StreamID != "last-turn" || chunk.Ctrl.ErrorCode != "ASR_FINALIZATION_TIMEOUT" || !chunk.Ctrl.ErrorRetryable {
				t.Fatalf("wrong timeout terminal: %+v", chunk.Ctrl)
			}
			if _, text := chunk.Part.(genx.Text); !text {
				t.Fatal("text-only session emitted an audio error")
			}
			switch chunk.Role {
			case genx.RoleUser:
				transcriptErrors++
			case genx.RoleModel:
				assistantErrors++
			}
		}
		if transcriptErrors != 1 || assistantErrors != 1 || opener.callCount() != 1 {
			t.Fatalf("transcript errors=%d, assistant errors=%d, sessions=%d", transcriptErrors, assistantErrors, opener.callCount())
		}
	})
}
