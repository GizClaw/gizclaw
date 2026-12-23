package audiodock

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	"github.com/GizClaw/gizclaw-go/pkgs/genx/internal/streamkit"
)

func TestTextAgentWaitsForASRTerminalAcrossControlEOSOrder(t *testing.T) {
	for _, controlFirst := range []bool{true, false} {
		name := "audio-before-control"
		if controlFirst {
			name = "control-before-audio"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			partialSeen := make(chan struct{})
			asr := transformerFunc(func(_ context.Context, input genx.Stream) (genx.Stream, error) {
				output := streamkit.NewOutput(streamkit.OutputConfig{})
				go func() {
					defer output.Close()
					for {
						chunk, err := input.Next()
						if err != nil {
							return
						}
						if chunk == nil {
							continue
						}
						if blob, ok := chunk.Part.(*genx.Blob); ok && len(blob.Data) > 0 {
							_ = output.Push(&genx.MessageChunk{Role: genx.RoleUser, Name: "transcript", Part: genx.Text("partial"), Ctrl: &genx.StreamCtrl{StreamID: "speech", Label: "transcript", BeginOfStream: true}})
						}
						if chunk.IsEndOfStream() {
							_ = output.Push(&genx.MessageChunk{Role: genx.RoleUser, Name: "transcript", Part: genx.Text(" final"), Ctrl: &genx.StreamCtrl{StreamID: "speech", Label: "transcript", EndOfStream: true}})
						}
					}
				}()
				return output, nil
			})
			agent := transformerFunc(func(_ context.Context, input genx.Stream) (genx.Stream, error) {
				output := streamkit.NewOutput(streamkit.OutputConfig{})
				go func() {
					defer output.Close()
					var text strings.Builder
					announced := false
					for {
						chunk, err := input.Next()
						if err != nil {
							return
						}
						if chunk == nil {
							continue
						}
						if part, ok := chunk.Part.(genx.Text); ok {
							text.WriteString(string(part))
							if !announced && string(part) == "partial" {
								close(partialSeen)
								announced = true
							}
						}
						if chunk.IsEndOfStream() && text.Len() > 0 {
							_ = output.Push(&genx.MessageChunk{Role: genx.RoleModel, Part: genx.Text(text.String()), Ctrl: &genx.StreamCtrl{StreamID: genx.NewStreamID(), BeginOfStream: true, EndOfStream: true}})
						}
					}
				}()
				return output, nil
			})
			dock, err := New(Config{Agent: agent, ASR: asr})
			if err != nil {
				t.Fatal(err)
			}
			input := genx.NewRealtimeStream(genx.WithRealtimeStreamDelay(0))
			output, err := dock.Transform(ctx, input)
			if err != nil {
				t.Fatal(err)
			}
			defer output.Close()
			push := func(part genx.Part, bos, eos bool) {
				t.Helper()
				if err := input.Push(ctx, &genx.MessageChunk{Role: genx.RoleUser, Part: part, Ctrl: &genx.StreamCtrl{StreamID: "speech", BeginOfStream: bos, EndOfStream: eos}}); err != nil {
					t.Fatal(err)
				}
			}
			push(nil, true, false)
			push(&genx.Blob{MIMEType: "audio/pcm"}, true, false)
			push(&genx.Blob{MIMEType: "audio/pcm", Data: []byte{1, 0}}, false, false)
			select {
			case <-partialSeen:
			case <-ctx.Done():
				t.Fatal("Agent did not receive partial ASR text")
			}
			if controlFirst {
				push(nil, false, true)
			}
			push(&genx.Blob{MIMEType: "audio/pcm"}, false, true)
			if !controlFirst {
				push(nil, false, true)
			}
			if err := input.Close(); err != nil {
				t.Fatal(err)
			}
			var replies []string
			for {
				chunk, err := output.Next()
				if err != nil {
					if !streamDone(err) {
						t.Fatal(err)
					}
					break
				}
				if chunk != nil && chunk.Role == genx.RoleModel {
					if text, ok := chunk.Part.(genx.Text); ok && text != "" {
						replies = append(replies, string(text))
					}
				}
			}
			if len(replies) != 1 || replies[0] != "partial final" {
				t.Fatalf("replies=%q, want one complete ASR reply", replies)
			}
		})
	}
}

func TestBareControlCancelEOSClosesOpenASRSession(t *testing.T) {
	for _, agentAudio := range []bool{false, true} {
		name := "text-agent"
		if agentAudio {
			name = "audio-agent"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			asrCancelSeen := make(chan *genx.MessageChunk, 1)
			asr := transformerFunc(func(_ context.Context, input genx.Stream) (genx.Stream, error) {
				output := streamkit.NewOutput(streamkit.OutputConfig{})
				go func() {
					defer output.Close()
					for {
						chunk, err := input.Next()
						if err != nil {
							return
						}
						if chunk == nil {
							continue
						}
						if chunk.IsEndOfStream() {
							if genx.StreamError(chunk.Ctrl) != nil {
								select {
								case asrCancelSeen <- chunk.Clone():
								default:
								}
								term := &genx.MessageChunk{
									Role: genx.RoleUser,
									Name: "transcript",
									Part: genx.Text(""),
									Ctrl: &genx.StreamCtrl{
										StreamID:      dockStreamID(chunk),
										Label:         "transcript",
										BeginOfStream: true,
										EndOfStream:   true,
										Error:         chunk.Ctrl.Error,
										ErrorCode:     chunk.Ctrl.ErrorCode,
									},
								}
								_ = output.Push(term)
								continue
							}
							_ = output.Push(&genx.MessageChunk{
								Role: genx.RoleUser,
								Name: "transcript",
								Part: genx.Text("second turn"),
								Ctrl: &genx.StreamCtrl{StreamID: dockStreamID(chunk), Label: "transcript", BeginOfStream: true, EndOfStream: true},
							})
						}
					}
				}()
				return output, nil
			})
			agent := transformerFunc(func(_ context.Context, input genx.Stream) (genx.Stream, error) {
				output := streamkit.NewOutput(streamkit.OutputConfig{})
				go func() {
					defer output.Close()
					for {
						chunk, err := input.Next()
						if err != nil {
							return
						}
						if chunk == nil {
							continue
						}
						if chunk.IsEndOfStream() && genx.StreamError(chunk.Ctrl) == nil {
							if text, ok := chunk.Part.(genx.Text); ok && text != "" {
								_ = output.Push(&genx.MessageChunk{
									Role: genx.RoleModel,
									Part: genx.Text("reply:" + string(text)),
									Ctrl: &genx.StreamCtrl{StreamID: genx.NewStreamID(), BeginOfStream: true, EndOfStream: true},
								})
							}
							if blob, ok := chunk.Part.(*genx.Blob); ok && strings.HasPrefix(blob.MIMEType, "audio/") {
								_ = output.Push(&genx.MessageChunk{
									Role: genx.RoleModel,
									Part: genx.Text("reply:audio"),
									Ctrl: &genx.StreamCtrl{StreamID: genx.NewStreamID(), BeginOfStream: true, EndOfStream: true},
								})
							}
						}
					}
				}()
				return output, nil
			})
			dock, err := New(Config{Agent: agent, ASR: asr, AgentAudioInput: agentAudio})
			if err != nil {
				t.Fatal(err)
			}
			input := genx.NewRealtimeStream(genx.WithRealtimeStreamDelay(0))
			output, err := dock.Transform(ctx, input)
			if err != nil {
				t.Fatal(err)
			}
			defer output.Close()

			push := func(chunk *genx.MessageChunk) {
				t.Helper()
				if err := input.Push(ctx, chunk); err != nil {
					t.Fatal(err)
				}
			}
			// Turn 1: control BOS + audio BOS + audio payload + bare control cancel EOS.
			push(&genx.MessageChunk{Role: genx.RoleUser, Ctrl: &genx.StreamCtrl{StreamID: "turn-1", BeginOfStream: true}})
			push(&genx.MessageChunk{Role: genx.RoleUser, Part: &genx.Blob{MIMEType: "audio/pcm"}, Ctrl: &genx.StreamCtrl{StreamID: "turn-1", BeginOfStream: true}})
			push(&genx.MessageChunk{Role: genx.RoleUser, Part: &genx.Blob{MIMEType: "audio/pcm", Data: []byte{1, 2}}, Ctrl: &genx.StreamCtrl{StreamID: "turn-1"}})
			push(&genx.MessageChunk{Role: genx.RoleUser, Ctrl: &genx.StreamCtrl{StreamID: "turn-1", EndOfStream: true, ErrorCode: "canceled", Error: "canceled"}})

			select {
			case got := <-asrCancelSeen:
				blob, ok := got.Part.(*genx.Blob)
				if !ok || blob.MIMEType != "audio/pcm" {
					t.Fatalf("ASR cancel part = %#v, want audio/pcm Blob", got.Part)
				}
				if got.Ctrl == nil || got.Ctrl.StreamID != "turn-1" || got.Ctrl.ErrorCode != "canceled" || got.Ctrl.Error != "canceled" {
					t.Fatalf("ASR cancel ctrl = %#v", got.Ctrl)
				}
			case <-ctx.Done():
				t.Fatal("ASR did not receive cancel EOS converted from bare control cancel")
			}

			// Turn 2: normal audio turn succeeds on the same dock.
			push(&genx.MessageChunk{Role: genx.RoleUser, Ctrl: &genx.StreamCtrl{StreamID: "turn-2", BeginOfStream: true}})
			push(&genx.MessageChunk{Role: genx.RoleUser, Part: &genx.Blob{MIMEType: "audio/pcm", Data: []byte{3, 4}}, Ctrl: &genx.StreamCtrl{StreamID: "turn-2", BeginOfStream: true}})
			push(&genx.MessageChunk{Role: genx.RoleUser, Part: &genx.Blob{MIMEType: "audio/pcm"}, Ctrl: &genx.StreamCtrl{StreamID: "turn-2", EndOfStream: true}})
			if err := input.Close(); err != nil {
				t.Fatal(err)
			}

			var replies []string
			for {
				chunk, err := output.Next()
				if err != nil {
					if !streamDone(err) {
						t.Fatal(err)
					}
					break
				}
				if chunk != nil && chunk.Role == genx.RoleModel {
					if text, ok := chunk.Part.(genx.Text); ok && text != "" {
						replies = append(replies, string(text))
					}
				}
			}
			want := "reply:second turn"
			if agentAudio {
				want = "reply:audio"
			}
			if len(replies) != 1 || replies[0] != want {
				t.Fatalf("replies = %q, want [%q]", replies, want)
			}
		})
	}
}

func TestNonAudioBOSSupersedingOpenAudioInterruptsASR(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	asrTurn1Seen := make(chan struct{})
	asrInterruptSeen := make(chan *genx.MessageChunk, 1)
	asr := transformerFunc(func(_ context.Context, input genx.Stream) (genx.Stream, error) {
		output := streamkit.NewOutput(streamkit.OutputConfig{})
		go func() {
			defer output.Close()
			turn1Seen := false
			for {
				chunk, err := input.Next()
				if err != nil {
					return
				}
				if chunk == nil {
					continue
				}
				if !turn1Seen && dockStreamID(chunk) == "turn-1" {
					turn1Seen = true
					close(asrTurn1Seen)
				}
				if chunk.IsEndOfStream() && genx.StreamError(chunk.Ctrl) != nil {
					select {
					case asrInterruptSeen <- chunk.Clone():
					default:
					}
				}
			}
		}()
		return output, nil
	})
	agent := transformerFunc(func(_ context.Context, input genx.Stream) (genx.Stream, error) {
		output := streamkit.NewOutput(streamkit.OutputConfig{})
		go func() {
			defer output.Close()
			for {
				if _, err := input.Next(); err != nil {
					return
				}
			}
		}()
		return output, nil
	})
	dock, err := New(Config{Agent: agent, ASR: asr})
	if err != nil {
		t.Fatal(err)
	}
	input := genx.NewRealtimeStream(genx.WithRealtimeStreamDelay(0))
	output, err := dock.Transform(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()

	if err := input.Push(ctx, &genx.MessageChunk{Role: genx.RoleUser, Part: &genx.Blob{MIMEType: "audio/pcm", Data: []byte{1, 2}}, Ctrl: &genx.StreamCtrl{StreamID: "turn-1", BeginOfStream: true}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-asrTurn1Seen:
	case <-ctx.Done():
		t.Fatal("ASR did not receive turn-1 audio")
	}
	// A non-audio BOS with a new StreamID supersedes turn-1 without waiting for turn-2 audio.
	if err := input.Push(ctx, &genx.MessageChunk{Role: genx.RoleUser, Ctrl: &genx.StreamCtrl{StreamID: "turn-2", BeginOfStream: true}}); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-asrInterruptSeen:
		blob, ok := got.Part.(*genx.Blob)
		if !ok || blob.MIMEType != "audio/pcm" {
			t.Fatalf("ASR interrupt part = %#v, want audio/pcm Blob", got.Part)
		}
		if got.Ctrl == nil || got.Ctrl.StreamID != "turn-1" || got.Ctrl.Error != "interrupted" {
			t.Fatalf("ASR interrupt ctrl = %#v", got.Ctrl)
		}
	case <-ctx.Done():
		t.Fatal("ASR did not receive synthetic interrupted EOS when superseded by non-audio BOS")
	}
	_ = input.Close()
}
