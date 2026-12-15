package eino

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	"github.com/GizClaw/gizclaw-go/pkgs/genx/agentkit/audiodock"
	"github.com/GizClaw/gizclaw-go/pkgs/genx/internal/streamkit"
	"github.com/cloudwego/eino/schema"
	"github.com/google/jsonschema-go/jsonschema"
)

type noticeTestTTS struct{}

func (noticeTestTTS) Transform(ctx context.Context, _ string, input genx.Stream) (genx.Stream, error) {
	return streamkit.NewTTSStream(ctx, input, streamkit.OutputConfig{}, "audio/opus",
		func(_ context.Context, text string, _ streamkit.TTSMeta, _ string, emit func([]byte) error) error {
			if strings.TrimSpace(text) == "我先找找。" {
				return emit([]byte{1})
			}
			return emit([]byte{2})
		}), nil
}

type noticeTestInvoker struct {
	*einoToolInvoker
	alias string
}

func (invoker noticeTestInvoker) ResolveTools(ctx context.Context) ([]genx.ToolDefinition, error) {
	definitions, err := invoker.einoToolInvoker.ResolveTools(ctx)
	if err == nil {
		definitions[0].Alias = invoker.alias
	}
	return definitions, err
}

func TestToolWaitNotice(t *testing.T) {
	const alias = "litelink.call_tool.search_catalog"
	const cue = "我先找找。 "
	for _, scenario := range []struct {
		name   string
		alias  string
		wait   time.Duration
		verify bool
		start  bool
		want   bool
	}{
		{name: "quick search", alias: alias, wait: 100 * time.Millisecond},
		{name: "start notice with immediate repeated searches", alias: alias, start: true, want: true},
		{name: "start notice with unrelated calls", alias: "music.play", start: true},
		{name: "slow search", alias: alias, wait: 2 * time.Second, want: true},
		{name: "unrelated tool", alias: "music.play", wait: 2 * time.Second},
		{name: "verified slow search", alias: alias, wait: 2 * time.Second, want: true, verify: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				searches := 0
				var firstSearchReturned atomic.Bool
				invoker := noticeTestInvoker{alias: scenario.alias, einoToolInvoker: &einoToolInvoker{
					invoke: func(value string) (any, error) {
						searches++
						time.Sleep(scenario.wait)
						if searches == 1 {
							firstSearchReturned.Store(true)
						}
						return map[string]string{"found": value}, nil
					},
				}}
				search := func(id string) *schema.Message {
					return schema.AssistantMessage("", []schema.ToolCall{
						{ID: id, Type: "function", Function: schema.FunctionCall{Name: "lookup", Arguments: `{"value":"小鸟飞飞"}`}},
					})
				}
				chat := &scriptedChatModel{rounds: [][]*schema.Message{
					{search("first")}, {search("second")}, {schema.AssistantMessage("找到了。", nil)},
				}}
				config := chatConfig(&componentMapResolver{chat: chat})
				config.ToolInvoker = invoker
				for _, node := range config.Graph.Nodes {
					if node.ChatModel == nil {
						continue
					}
					if scenario.start {
						node.ChatModel.ToolStartNotice = &ToolStartNotice{ToolAlias: alias, Messages: []string{strings.TrimSpace(cue)}}
					} else {
						node.ChatModel.ToolWaitNotice = &ToolWaitNotice{
							ToolAlias: alias, Delay: time.Second, Messages: []string{strings.TrimSpace(cue)},
						}
					}
				}
				if scenario.verify {
					config.VerifyToolResponse = func(_ context.Context, _ genx.ToolConversation, reply string) (string, error) {
						if reply != "找到了。" {
							t.Errorf("verified reply = %q", reply)
						}
						return "", nil
					}
				}
				transformer, err := New(t.Context(), config)
				if err != nil {
					t.Fatal(err)
				}
				defer transformer.Close()
				dock, err := audiodock.New(audiodock.Config{
					Agent: transformer, TTS: noticeTestTTS{},
					ResolveVoice: func(context.Context, audiodock.VoiceRequest) (string, error) { return "voice/test", nil },
				})
				if err != nil {
					t.Fatal(err)
				}
				output, err := dock.Transform(t.Context(), textInput("播放小鸟飞飞"))
				if err != nil {
					t.Fatal(err)
				}
				defer output.Close()
				firstNotice, cueAudio, final := 0, 0, false
				for {
					chunk, err := output.Next()
					if err != nil {
						break
					}
					switch part := chunk.Part.(type) {
					case genx.Text:
						if part == genx.Text(cue) {
							firstNotice++
							synctest.Wait()
							if !scenario.start && firstSearchReturned.Load() {
								t.Error("notice arrived after the search returned")
							}
						}
						final = final || part == genx.Text("找到了。")
					case *genx.Blob:
						if len(part.Data) > 0 && part.Data[0] == 1 {
							cueAudio++
							synctest.Wait()
							if !scenario.start && firstSearchReturned.Load() {
								t.Error("notice audio arrived after the search returned")
							}
						}
					}
				}
				wantNotices := 0
				if scenario.want {
					wantNotices = 1
				}
				if !final || searches != 2 || firstNotice != wantNotices || cueAudio != wantNotices {
					t.Fatalf("final=%t, tool calls=%d, notices=%d, audio=%d", final, searches, firstNotice, cueAudio)
				}
			})
		})
	}
}

func TestToolWaitNoticeCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		stop := scheduleToolWaitNotice(ctx, time.Second, func() error {
			t.Error("notice ran after cancellation")
			return nil
		})
		cancel()
		time.Sleep(2 * time.Second)
		if sent, err := stop(); sent || err != nil {
			t.Fatalf("sent=%t err=%v", sent, err)
		}
	})
}

func TestToolWaitNoticeTurnScope(t *testing.T) {
	const alias = "litelink.call_tool.search_catalog"
	const cue = "我先找找。 "
	lookup := func(id, text string) *schema.Message {
		return schema.AssistantMessage(text, []schema.ToolCall{
			{ID: id, Type: "function", Function: schema.FunctionCall{Name: "lookup", Arguments: `{"value":"小鸟飞飞"}`}},
		})
	}
	for _, scenario := range []struct {
		name   string
		scope  ToolWaitNoticeScope
		lead   string
		calls  int
		verify bool
		want   bool
	}{
		// Each call returns within the delay; only the turn scope sees the whole chain.
		{name: "call scope ignores the chain", scope: ToolWaitNoticeScopeCall, calls: 2},
		{name: "turn scope covers the chain", scope: ToolWaitNoticeScopeTurn, calls: 2, want: true},
		{name: "reply within the delay", scope: ToolWaitNoticeScopeTurn, calls: 1},
		{name: "text before the first search", scope: ToolWaitNoticeScopeTurn, lead: "好的。", calls: 2},
		{name: "verified chain", scope: ToolWaitNoticeScopeTurn, calls: 2, verify: true, want: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				invoked := 0
				invoker := noticeTestInvoker{alias: alias, einoToolInvoker: &einoToolInvoker{
					invoke: func(value string) (any, error) {
						invoked++
						time.Sleep(600 * time.Millisecond)
						return map[string]string{"found": value}, nil
					},
				}}
				rounds := [][]*schema.Message{{lookup("first", scenario.lead)}}
				if scenario.calls == 2 {
					rounds = append(rounds, []*schema.Message{lookup("second", "")})
				}
				rounds = append(rounds, []*schema.Message{schema.AssistantMessage("找到了。", nil)})
				config := chatConfig(&componentMapResolver{chat: &scriptedChatModel{rounds: rounds}})
				config.ToolInvoker = invoker
				for _, node := range config.Graph.Nodes {
					if node.ChatModel != nil {
						node.ChatModel.ToolWaitNotice = &ToolWaitNotice{
							ToolAlias: alias, Delay: time.Second, Messages: []string{strings.TrimSpace(cue)}, Scope: scenario.scope,
						}
					}
				}
				if scenario.verify {
					config.VerifyToolResponse = func(context.Context, genx.ToolConversation, string) (string, error) { return "", nil }
				}
				transformer, err := New(t.Context(), config)
				if err != nil {
					t.Fatal(err)
				}
				defer transformer.Close()
				output, err := transformer.Transform(t.Context(), textInput("播放小鸟飞飞"))
				if err != nil {
					t.Fatal(err)
				}
				defer output.Close()
				var texts []string
				for {
					chunk, err := output.Next()
					if err != nil {
						break
					}
					if part, ok := chunk.Part.(genx.Text); ok && part != "" {
						texts = append(texts, string(part))
					}
				}
				notices, firstReply := 0, -1
				for index, text := range texts {
					if text == cue {
						notices++
						if firstReply >= 0 {
							t.Errorf("notice followed reply text: %q", texts)
						}
					} else if firstReply < 0 {
						firstReply = index
					}
				}
				wantNotices := 0
				if scenario.want {
					wantNotices = 1
				}
				if invoked != scenario.calls || notices != wantNotices || firstReply < 0 || texts[len(texts)-1] != "找到了。" {
					t.Fatalf("calls=%d, notices=%d, texts=%q", invoked, notices, texts)
				}
			})
		})
	}
}

type searchNoticeInvoker struct {
	delay time.Duration
}

func (searchNoticeInvoker) ResolveTools(context.Context) ([]genx.ToolDefinition, error) {
	args := &jsonschema.Schema{Type: "object"}
	return []genx.ToolDefinition{
		{Name: "web_search", Alias: "web.search", Argument: args},
		{Name: "mcp__lookup", Alias: "litelink.call_tool.search_catalog", Argument: args},
		{Name: "music_status", Alias: "music.status", Argument: args},
	}, nil
}

func (invoker searchNoticeInvoker) InvokeTool(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	time.Sleep(invoker.delay)
	return json.RawMessage("{}"), nil
}

func TestToolWaitNoticeSharedAliases(t *testing.T) {
	const delay = 300 * time.Millisecond
	const cue = "我先找找。"
	const reply = "找到了。"
	for _, test := range []struct {
		name   string
		tools  []string
		scope  ToolWaitNoticeScope
		wait   time.Duration
		wantAt time.Duration
	}{
		// Two individually fast calls must share the original deadline, in either order.
		{"catalog first", []string{"mcp__lookup", "web_search"}, ToolWaitNoticeScopeTurn, 200 * time.Millisecond, delay},
		{"web first", []string{"web_search", "mcp__lookup"}, ToolWaitNoticeScopeTurn, 200 * time.Millisecond, delay},
		{"fast reply", []string{"web_search", "mcp__lookup"}, ToolWaitNoticeScopeTurn, 100 * time.Millisecond, 0},
		{"no repeat", []string{"web_search", "mcp__lookup", "web_search"}, ToolWaitNoticeScopeTurn, time.Second, delay},
		{"unrelated only", []string{"music_status"}, ToolWaitNoticeScopeTurn, time.Second, 0},
		{"unrelated first", []string{"music_status", "web_search"}, ToolWaitNoticeScopeTurn, time.Second, time.Second + delay},
		{"call ends early", []string{"web_search", "mcp__lookup"}, ToolWaitNoticeScopeCall, 200 * time.Millisecond, 0},
		{"default counts once", []string{"web_search", "mcp__lookup"}, "", time.Second, delay},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				chat := &scriptedChatModel{}
				for i, name := range test.tools {
					call := schema.ToolCall{ID: fmt.Sprintf("call-%d", i), Type: "function", Function: schema.FunctionCall{Name: name, Arguments: "{}"}}
					chat.rounds = append(chat.rounds, []*schema.Message{schema.AssistantMessage("", []schema.ToolCall{call})})
				}
				chat.rounds = append(chat.rounds, []*schema.Message{schema.AssistantMessage(reply, nil)})
				config := chatConfig(&componentMapResolver{chat: chat})
				config.ToolInvoker = searchNoticeInvoker{delay: test.wait}
				config.Graph.Nodes[1].ChatModel.ToolWaitNotice = &ToolWaitNotice{
					ToolAlias: "litelink.call_tool.search_catalog", AdditionalToolAliases: []string{"web.search"},
					Delay: delay, Scope: test.scope, Messages: []string{cue},
				}
				transformer, err := New(t.Context(), config)
				if err != nil {
					t.Fatal(err)
				}
				defer transformer.Close()
				start := time.Now()
				output, err := transformer.Transform(t.Context(), textInput("帮我查查"))
				if err != nil {
					t.Fatal(err)
				}
				defer output.Close()
				var text strings.Builder
				for {
					chunk, err := output.Next()
					if errors.Is(err, io.EOF) {
						break
					}
					if err != nil {
						t.Fatal(err)
					}
					if part, ok := chunk.Part.(genx.Text); ok {
						if part == cue+" " && time.Since(start) != test.wantAt {
							t.Errorf("notice at %v, want %v", time.Since(start), test.wantAt)
						}
						text.WriteString(string(part))
					}
				}
				want := reply
				if test.wantAt != 0 {
					want = cue + " " + reply
				}
				if text.String() != want {
					t.Fatalf("output = %q, want %q", text.String(), want)
				}
			})
		})
	}
}

func TestToolWaitNoticeResolvesCurrentCatalog(t *testing.T) {
	notice := &ToolWaitNotice{
		ToolAlias: "litelink.call_tool.search_catalog", AdditionalToolAliases: []string{"web.search", "lookup"},
		Delay: 300 * time.Millisecond, Messages: []string{"我先查查。"},
	}
	// Only the additional alias is granted, and its wire name differs from its alias.
	invoker := noticeTestInvoker{alias: "web.search", einoToolInvoker: &einoToolInvoker{}}
	_, names, _, err := einoToolCatalog(t.Context(), invoker, notice, nil)
	if err != nil || len(names) != 1 || names[0] != "lookup" {
		t.Fatalf("resolved waiting tools = %q, error = %v", names, err)
	}
	// A later round reuses the wire name for an unrelated tool. Matching a
	// configured alias against the wire name alone would start a stale timer.
	invoker.alias = "music.status"
	_, names, _, err = einoToolCatalog(t.Context(), invoker, notice, nil)
	if err != nil || len(names) != 0 {
		t.Fatalf("resolved waiting tools after revocation = %q, error = %v", names, err)
	}
}

func TestToolWaitNoticeAliasValidation(t *testing.T) {
	maximum := make([]string, 15)
	for i := range maximum {
		maximum[i] = fmt.Sprintf("alias.%d", i)
	}
	for _, test := range []struct {
		name       string
		primary    string
		additional []string
		start      string
		valid      bool
	}{
		{"single", "catalog", nil, "", true},
		{"additional with separate start", "catalog", []string{"web.search"}, "other", true},
		{"maximum", "catalog", maximum, "", true},
		{"missing primary", "", []string{"web.search"}, "", false},
		{"explicitly empty", "catalog", []string{}, "", false},
		{"too many", "catalog", append(maximum, "other"), "", false},
		{"empty alias", "catalog", []string{""}, "", false},
		{"whitespace", "catalog", []string{" web.search"}, "", false},
		{"too long", "catalog", []string{strings.Repeat("a", 257)}, "", false},
		{"duplicate primary", "catalog", []string{"catalog"}, "", false},
		{"duplicate additional", "catalog", []string{"web.search", "other", "web.search"}, "", false},
		{"start overlaps primary", "catalog", []string{"web.search"}, "catalog", false},
		{"start overlaps additional", "catalog", []string{"web.search"}, "web.search", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := chatConfig(&componentMapResolver{})
			node := config.Graph.Nodes[1].ChatModel
			node.ToolWaitNotice = &ToolWaitNotice{
				ToolAlias: test.primary, AdditionalToolAliases: test.additional,
				Delay: 300 * time.Millisecond, Messages: []string{"我先查查。"},
			}
			if test.start != "" {
				node.ToolStartNotice = &ToolStartNotice{ToolAlias: test.start, Messages: []string{"好的。"}}
			}
			if err := ValidateConfig(config); (err == nil) != test.valid {
				t.Fatalf("ValidateConfig() error = %v, want valid=%v", err, test.valid)
			}
		})
	}
}

func TestTurnWaitNotice(t *testing.T) {
	t.Run("cancelled turn", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			notice := &turnWaitNotice{}
			notice.start(ctx, time.Second, func() error {
				t.Error("notice ran after cancellation")
				return nil
			})
			cancel()
			time.Sleep(2 * time.Second)
			if err := notice.finish(); err != nil {
				t.Fatal(err)
			}
		})
	})
	t.Run("single notice and error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			published := 0
			failure := errors.New("emit failed")
			notice := &turnWaitNotice{}
			publish := func() error { published++; return failure }
			notice.start(t.Context(), time.Second, publish)
			notice.start(t.Context(), time.Millisecond, publish)
			time.Sleep(3 * time.Second)
			if err := notice.finish(); !errors.Is(err, failure) {
				t.Fatalf("first finish = %v", err)
			}
			if err := notice.finish(); err != nil {
				t.Fatalf("second finish = %v", err)
			}
			notice.start(t.Context(), time.Millisecond, publish)
			time.Sleep(time.Second)
			if published != 1 {
				t.Fatalf("published %d notices", published)
			}
		})
	})
	t.Run("finish waits for an in-flight notice", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var published atomic.Bool
			notice := &turnWaitNotice{}
			notice.start(t.Context(), time.Second, func() error {
				time.Sleep(2 * time.Second)
				published.Store(true)
				return nil
			})
			time.Sleep(1500 * time.Millisecond)
			if err := notice.finish(); err != nil {
				t.Fatal(err)
			}
			if !published.Load() {
				t.Fatal("finish returned while the notice was still being published")
			}
		})
	})
	t.Run("nil notice", func(t *testing.T) {
		var notice *turnWaitNotice
		notice.start(t.Context(), time.Millisecond, func() error { t.Error("nil notice published"); return nil })
		if err := notice.finish(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestToolWaitNoticeScopeValidation(t *testing.T) {
	base := ToolWaitNotice{ToolAlias: "litelink.call_tool.search_catalog", Delay: time.Second, Messages: []string{"我先找找。"}}
	for scope, want := range map[ToolWaitNoticeScope]bool{"": true, ToolWaitNoticeScopeCall: true, ToolWaitNoticeScopeTurn: true, "round": false} {
		notice := base
		notice.Scope = scope
		if notice.valid() != want {
			t.Errorf("scope %q valid = %t", scope, !want)
		}
	}
}
