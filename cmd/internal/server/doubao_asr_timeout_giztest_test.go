package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	giztestcmd "github.com/GizClaw/gizclaw-go/cmd/internal/commands/giztest"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/apitypes"
	"github.com/GizClaw/gizclaw-go/pkgs/giztest"
	"github.com/GizClaw/gizclaw-go/sdk/go/gizcli"
	"github.com/GizClaw/gizclaw-go/sdk/go/gizcli/adminresource"
)

// TestDoubaoASRPacketWaitTimeoutGiztest runs the production Server, Edge,
// WebRTC, AudioDock, Doubao SAUC ASR SDK/transformer, Eino, and Giztest runner
// against a local loopback protocol fixture covering the three production
// Doubao 45000081 scenarios:
//   - PTT bare control cancel closes the provider ASR socket immediately.
//   - Realtime mid-utterance 45000081 closes the open interim transcript as
//     interrupted and reopens ASR on the same input stream.
//   - PTT mid-turn 45000081 preserves committed text, reopens without duplicate
//     BOS, retains the attempt-failed WARN diagnostic, and keeps the runtime
//     alive for follow-up turns.
func TestDoubaoASRPacketWaitTimeoutGiztest(t *testing.T) {
	scenarios := []struct {
		name              string
		doc               string
		wantSessions      int32
		want45000081      int32
		wantClosedCancel  int32
		wantChats         []string
		wantAttemptFailed int
	}{
		{
			name:             "ptt-bare-cancel",
			doc:              "ptt-bare-cancel.giztest.yaml",
			wantSessions:     2,
			wantClosedCancel: 1,
			wantChats:        []string{"after cancel"},
		},
		{
			name:         "realtime-interim-timeout",
			doc:          "realtime-interim-timeout.giztest.yaml",
			wantSessions: 2,
			want45000081: 1,
			wantChats:    []string{"recovered realtime"},
		},
		{
			name:              "ptt-uplink-stall",
			doc:               "ptt-uplink-stall.giztest.yaml",
			wantSessions:      3,
			want45000081:      1,
			wantChats:         []string{"第一段，第二段。", "断流后下一轮。"},
			wantAttemptFailed: 1,
		},
	}

	root := filepath.Join("..", "..", "..", "tests", "gizclaw-e2e", "testdata", "doubao-asr-timeout")
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			var logBuf lockedBuffer
			previousLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo})))
			t.Cleanup(func() { slog.SetDefault(previousLogger) })

			fixture := &doubaoASRTimeoutFixture{scenario: sc.name}
			provider := httptest.NewServer(http.HandlerFunc(fixture.serve))
			t.Cleanup(provider.Close)
			useLocalSpeechSocket(t, provider)

			withPeerControlServer(t, 8, func(ctx context.Context, _ *gizclaw.Server, admin *gizcli.Client, _, edgeURL string) {
				raw, err := os.ReadFile(filepath.Join(root, "resources.json"))
				if err != nil {
					t.Fatal(err)
				}
				var resource apitypes.Resource
				if err := json.Unmarshal(bytes.ReplaceAll(raw, []byte("FIXTURE_ENDPOINT"), []byte(provider.URL)), &resource); err != nil {
					t.Fatal(err)
				}
				api, err := admin.ServerAdminClient()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := adminresource.NewClient(api, nil).ApplyResource(ctx, resource); err != nil {
					t.Fatal(err)
				}

				t.Setenv("GIZCLAW_TEST_ENDPOINT", edgeURL)
				t.Setenv("GIZCLAW_TEST_REGISTRATION_TOKEN", "local-peer-sync-test-token")

				dir := t.TempDir()
				if base := os.Getenv("GIZCLAW_DOUBAO_ASR_TIMEOUT_EVIDENCE"); base != "" {
					dir = filepath.Join(base, sc.name)
					if err := os.MkdirAll(dir, 0700); err != nil {
						t.Fatal(err)
					}
				}
				reportPath := filepath.Join(dir, "report.json")
				cmd := giztestcmd.NewCmd()
				var out bytes.Buffer
				cmd.SetOut(&out)
				cmd.SetErr(&out)
				cmd.SetArgs([]string{"run", filepath.Join(root, sc.doc), "--parallel", "1", "--report", reportPath})
				runErr := cmd.ExecuteContext(ctx)

				reportData, readErr := os.ReadFile(reportPath)
				if readErr != nil {
					t.Fatalf("missing giztest report: %v (runErr=%v)\n%s", readErr, runErr, out.String())
				}
				var report giztest.Report
				if err := json.Unmarshal(reportData, &report); err != nil {
					t.Fatal(err)
				}
				if runErr != nil || report.Status != "passed" || len(report.Tasks) != 1 {
					t.Fatalf("giztest %s failed: runErr=%v status=%s\noutput:\n%s\nreport:\n%s", sc.name, runErr, report.Status, out.String(), reportData)
				}
				for _, step := range append(report.Tasks[0].Steps, report.Tasks[0].Cleanup...) {
					if step.Status != "passed" {
						t.Fatalf("step %s status=%s err=%s", step.ID, step.Status, step.Error)
					}
				}
			})

			if got := fixture.sessions.Load(); got != sc.wantSessions {
				t.Fatalf("ASR provider sessions = %d, want %d", got, sc.wantSessions)
			}
			if got := fixture.sent45000081.Load(); got != sc.want45000081 {
				t.Fatalf("provider 45000081 frames sent = %d, want %d", got, sc.want45000081)
			}
			if got := fixture.closedOnCancel.Load(); got != sc.wantClosedCancel {
				t.Fatalf("cancel sessions closed before timeout = %d, want %d (timedOutOnCancel=%d)", got, sc.wantClosedCancel, fixture.timedOutOnCancel.Load())
			}
			if got := fixture.timedOutOnCancel.Load(); got != 0 {
				t.Fatalf("bare cancel left ASR session open until timeout (%d times)", got)
			}
			fixture.mu.Lock()
			chats := slices.Clone(fixture.chats)
			fixture.mu.Unlock()
			if !slices.Equal(chats, sc.wantChats) {
				t.Fatalf("chat requests = %q, want %q", chats, sc.wantChats)
			}

			var runtimeStarts, attemptFailed45000081, outputConsumerFailed, assistantRouteFailed, errorLogs int
			for line := range strings.SplitSeq(strings.TrimSpace(logBuf.String()), "\n") {
				if line == "" {
					continue
				}
				var rec map[string]any
				if json.Unmarshal([]byte(line), &rec) != nil {
					continue
				}
				level, _ := rec["level"].(string)
				msg, _ := rec["msg"].(string)
				if level == "ERROR" {
					errorLogs++
					t.Logf("unexpected server ERROR log: %s", line)
				}
				switch msg {
				case "agenthost: runtime starting":
					runtimeStarts++
				case "agenthost: output consumer failed":
					outputConsumerFailed++
				case "gizclaw: assistant route failed":
					assistantRouteFailed++
				case "doubao asr: attempt failed":
					if code, ok := rec["error_code"].(float64); ok && int(code) == 45000081 {
						attemptFailed45000081++
					}
				}
			}
			if runtimeStarts != 1 {
				t.Fatalf("agenthost runtime starts = %d, want 1 (no runtime restart)", runtimeStarts)
			}
			if outputConsumerFailed != 0 || assistantRouteFailed != 0 || errorLogs != 0 {
				t.Fatalf("unexpected server errors: output_consumer_failed=%d assistant_route_failed=%d error_logs=%d", outputConsumerFailed, assistantRouteFailed, errorLogs)
			}
			if attemptFailed45000081 != sc.wantAttemptFailed {
				t.Fatalf("doubao asr attempt failed (45000081) logs = %d, want %d", attemptFailed45000081, sc.wantAttemptFailed)
			}
		})
	}
}

type lockedBuffer struct {
	mu   sync.Mutex
	data []byte
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	b.data = append(b.data, p...)
	b.mu.Unlock()
	return len(p), nil
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	s := string(b.data)
	b.mu.Unlock()
	return s
}

type doubaoASRTimeoutFixture struct {
	scenario         string
	sessions         atomic.Int32
	sent45000081     atomic.Int32
	closedOnCancel   atomic.Int32
	timedOutOnCancel atomic.Int32
	mu               sync.Mutex
	chats            []string
}

func (f *doubaoASRTimeoutFixture) serve(w http.ResponseWriter, r *http.Request) {
	if websocket.IsWebSocketUpgrade(r) {
		f.asr(w, r)
		return
	}
	switch r.URL.Path {
	case "/v1/t2a_v2":
		f.speech(w, r)
	case "/api/v3/chat/completions":
		f.chat(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *doubaoASRTimeoutFixture) speech(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Text          string `json:"text"`
		Stream        bool   `json:"stream"`
		StreamOptions struct {
			ExcludeAggregatedAudio bool `json:"exclude_aggregated_audio"`
		} `json:"stream_options"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request); err != nil || r.Method != http.MethodPost || !request.Stream || !request.StreamOptions.ExcludeAggregatedAudio {
		http.Error(w, "invalid speech request", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	write := func(audio []byte, final bool) error {
		status := 1
		if final {
			status = 2
		}
		payload, err := json.Marshal(map[string]any{
			"data":      map[string]any{"audio": hex.EncodeToString(audio), "status": status},
			"base_resp": map[string]any{"status_code": 0, "status_msg": "success"},
		})
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
			return err
		}
		w.(http.Flusher).Flush()
		return nil
	}
	// Synthesize a 1.0s voiced tone for "long-input" (50 Opus frames at 20ms)
	// and a shorter 200ms tone for assistant TTS replies.
	samples := 3200
	if request.Text == "long-input" {
		samples = 16000
	}
	pcm := make([]byte, samples*2)
	for i := range samples {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(12000*math.Sin(2*math.Pi*440*float64(i)/16000))))
	}
	for offset := 0; offset < len(pcm); offset += 640 {
		if err := write(pcm[offset:min(offset+640, len(pcm))], false); err != nil {
			return
		}
	}
	_ = write(nil, true)
}

func (f *doubaoASRTimeoutFixture) chat(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request); err != nil {
		http.Error(w, "invalid chat request", http.StatusBadRequest)
		return
	}
	var userText string
	for _, msg := range request.Messages {
		if msg.Role == "user" {
			_ = json.Unmarshal(msg.Content, &userText)
		}
	}
	f.mu.Lock()
	f.chats = append(f.chats, userText)
	f.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	reply := "reply: " + userText
	chunk, err := json.Marshal(map[string]any{
		"id":      "asr-timeout-fixture",
		"object":  "chat.completion.chunk",
		"model":   "protocol-fixture",
		"choices": []any{map[string]any{"delta": map[string]any{"role": "assistant", "content": reply}}},
	})
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
	w.(http.Flusher).Flush()
	_, _ = io.WriteString(w, "data: {\"id\":\"asr-timeout-fixture\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	w.(http.Flusher).Flush()
}

func (f *doubaoASRTimeoutFixture) asr(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	attempt := f.sessions.Add(1)

	readPCM := func(timeout time.Duration) ([]byte, bool, bool, error) {
		if timeout > 0 {
			_ = conn.SetReadDeadline(time.Now().Add(timeout))
		} else {
			_ = conn.SetReadDeadline(time.Time{})
		}
		_, frame, err := conn.ReadMessage()
		if err != nil {
			if netErr, ok := err.(interface{ Timeout() bool }); ok && netErr.Timeout() {
				return nil, false, true, nil
			}
			return nil, false, false, err
		}
		if len(frame) < 8 || frame[1]>>4 != 2 {
			return nil, false, false, nil
		}
		pcm := frame[8:]
		if frame[2]&15 == 1 {
			reader, err := gzip.NewReader(bytes.NewReader(pcm))
			if err != nil {
				return nil, false, false, err
			}
			pcm, err = io.ReadAll(io.LimitReader(reader, 2<<20))
			_ = reader.Close()
			if err != nil {
				return nil, false, false, err
			}
		}
		return pcm, frame[1]&2 != 0, false, nil
	}
	writeResult := func(seq uint32, final bool, text string, definite bool) error {
		payload, err := json.Marshal(map[string]any{
			"audio_info": map[string]any{"duration": 200},
			"result": map[string]any{
				"text": text,
				"utterances": []map[string]any{
					{"text": text, "start_time": 0, "end_time": 200, "definite": definite},
				},
			},
		})
		if err != nil {
			return err
		}
		flags := byte(0x91)
		if final {
			flags, seq = 0x93, ^uint32(0)
		}
		frame := []byte{0x11, flags, 0x10, 0}
		frame = binary.BigEndian.AppendUint32(frame, seq)
		frame = binary.BigEndian.AppendUint32(frame, uint32(len(payload)))
		return conn.WriteMessage(websocket.BinaryMessage, append(frame, payload...))
	}
	writePacketWaitTimeout := func() {
		f.sent45000081.Add(1)
		message := []byte("Timed out waiting for the next audio packet. The session has ended. Check audio delivery and start a new session.")
		frame := []byte{0x11, 0xf0, 0, 0}
		frame = binary.BigEndian.AppendUint32(frame, 45000081)
		frame = binary.BigEndian.AppendUint32(frame, uint32(len(message)))
		_ = conn.WriteMessage(websocket.BinaryMessage, append(frame, message...))
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	}
	closeNormal := func() {
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	}

	switch f.scenario {
	case "ptt-bare-cancel":
		if attempt == 1 {
			// Wait for initial audio, then arm a 400ms read deadline simulating
			// Doubao's packet-wait timeout. The server must close this socket
			// promptly on bare control cancel EOS before the deadline fires.
			received := 0
			for {
				deadline := time.Duration(0)
				if received > 0 {
					deadline = 400 * time.Millisecond
				}
				pcm, last, timedOut, err := readPCM(deadline)
				if timedOut {
					f.timedOutOnCancel.Add(1)
					writePacketWaitTimeout()
					return
				}
				if err != nil {
					if received > 0 {
						f.closedOnCancel.Add(1)
					}
					return
				}
				received += len(pcm)
				if last {
					return
				}
			}
		}
		// Session 2: normal follow-up PTT turn.
		for {
			_, last, _, err := readPCM(0)
			if err != nil {
				return
			}
			if last {
				_ = writeResult(1, true, "after cancel", true)
				closeNormal()
				return
			}
		}

	case "realtime-interim-timeout":
		if attempt == 1 {
			received := 0
			for {
				pcm, _, _, err := readPCM(0)
				if err != nil {
					return
				}
				received += len(pcm)
				if received < 3200 {
					continue
				}
				// Emit an unconfirmed interim hypothesis, wait briefly so it
				// reaches the pipeline, then terminate with 45000081.
				if err := writeResult(1, false, "please", false); err != nil {
					return
				}
				select {
				case <-time.After(100 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
				writePacketWaitTimeout()
				return
			}
		}
		// Session 2: reopened on the same realtime input stream; emit definite
		// utterance and keep reading until the peer ends the stream.
		received, emitted := 0, false
		for {
			pcm, last, _, err := readPCM(0)
			if err != nil {
				return
			}
			received += len(pcm)
			if !emitted && received >= 3200 {
				if err := writeResult(1, false, "recovered realtime", true); err != nil {
					return
				}
				emitted = true
			}
			if last {
				if !emitted {
					_ = writeResult(1, true, "recovered realtime", true)
				}
				closeNormal()
				return
			}
		}

	case "ptt-uplink-stall":
		switch attempt {
		case 1:
			received := 0
			for {
				pcm, last, _, err := readPCM(0)
				if err != nil {
					return
				}
				received += len(pcm)
				if last {
					return
				}
				if received < 3200 {
					continue
				}
				// Commit the first utterance mid-turn, then fail with 45000081
				// before the client sends audio EOS.
				if err := writeResult(1, false, "第一段，", true); err != nil {
					return
				}
				select {
				case <-time.After(100 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
				writePacketWaitTimeout()
				return
			}
		case 2:
			// Reopened on the same PTT turn for remaining audio through EOS.
			for {
				_, last, _, err := readPCM(0)
				if err != nil {
					return
				}
				if last {
					_ = writeResult(1, true, "第二段。", true)
					closeNormal()
					return
				}
			}
		default:
			// Follow-up PTT turn on the same runtime.
			for {
				_, last, _, err := readPCM(0)
				if err != nil {
					return
				}
				if last {
					_ = writeResult(1, true, "断流后下一轮。", true)
					closeNormal()
					return
				}
			}
		}
	}
}
