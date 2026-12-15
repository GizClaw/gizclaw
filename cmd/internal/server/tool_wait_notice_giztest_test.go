package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	giztestcmd "github.com/GizClaw/gizclaw-go/cmd/internal/commands/giztest"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/apitypes"
	"github.com/GizClaw/gizclaw-go/pkgs/giztest"
	"github.com/GizClaw/gizclaw-go/sdk/go/gizcli"
	"github.com/GizClaw/gizclaw-go/sdk/go/gizcli/adminresource"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// toolWaitNoticeSlowRound is how long the model fixture holds the round after
// the catalog search, standing in for the silent tool chain of a song request.
const toolWaitNoticeSlowRound = 3 * time.Second

type toolWaitNoticeFixture struct {
	mu          sync.Mutex
	rounds      []string
	searches    int
	webSearches atomic.Int32
}

// Run the committed Giztest with real Server, Edge, WebRTC, Eino, the MCP
// client and its tool alias. The model and the MCP catalog are local fixtures.
func TestToolWaitNoticeGiztest(t *testing.T) {
	fixture := &toolWaitNoticeFixture{}
	provider := http.NewServeMux()
	provider.HandleFunc("/api/v3/chat/completions", fixture.chat)
	speech := &podcastProtocolFixture{}
	provider.HandleFunc("/v1/t2a_v2", speech.speech)
	model := httptest.NewServer(provider)
	t.Cleanup(model.Close)
	catalog := mcp.NewServer(&mcp.Implementation{Name: "catalog-fixture", Version: "1"}, nil)
	mcp.AddTool(catalog, &mcp.Tool{Name: "search_catalog", Description: "Search the music catalog."},
		func(_ context.Context, _ *mcp.CallToolRequest, args struct {
			Q string `json:"q"`
		}) (*mcp.CallToolResult, any, error) {
			fixture.mu.Lock()
			fixture.searches++
			fixture.mu.Unlock()
			return nil, map[string]any{"results": []map[string]string{{"id": "music.bird-wings", "title": args.Q}}}, nil
		})
	mcp.AddTool(catalog, &mcp.Tool{Name: "search_web", Description: "Search the web."},
		func(ctx context.Context, _ *mcp.CallToolRequest, args struct {
			Q string `json:"q"`
		}) (*mcp.CallToolResult, any, error) {
			fixture.webSearches.Add(1)
			switch args.Q {
			case "delayed":
				select {
				case <-time.After(toolWaitNoticeSlowRound):
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				}
			case "fast":
			case "before-catalog":
				return nil, map[string]string{"result": "catalog lookup needed"}, nil
			default:
				return nil, nil, fmt.Errorf("unexpected web query %q", args.Q)
			}
			return nil, map[string]string{"result": "web fixture result"}, nil
		})
	mcpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return catalog },
		&mcp.StreamableHTTPOptions{JSONResponse: true, Stateless: true}))
	t.Cleanup(mcpServer.Close)

	withPeerControlServer(t, 8, func(ctx context.Context, _ *gizclaw.Server, admin *gizcli.Client, _, edgeURL string) {
		root := filepath.Join("..", "..", "..", "tests", "gizclaw-e2e", "testdata", "tool-wait-notice")
		data, err := os.ReadFile(filepath.Join(root, "resources.json"))
		if err != nil {
			t.Fatal(err)
		}
		const token = "local-tool-wait-notice-token"
		data = bytes.ReplaceAll(data, []byte("FIXTURE_ENDPOINT"), []byte(model.URL))
		data = bytes.ReplaceAll(data, []byte("FIXTURE_MCP"), []byte(mcpServer.URL))
		data = bytes.ReplaceAll(data, []byte("FIXTURE_TOKEN"), []byte(token))
		var resource apitypes.Resource
		if err := json.Unmarshal(data, &resource); err != nil {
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
		t.Setenv("GIZCLAW_TEST_REGISTRATION_TOKEN", token)
		directory := os.Getenv("GIZCLAW_TOOL_WAIT_NOTICE_EVIDENCE")
		if directory == "" {
			directory = t.TempDir()
		}
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
		reportPath := filepath.Join(directory, "giztest.json")
		command := giztestcmd.NewCmd()
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetErr(&output)
		command.SetArgs([]string{"run", filepath.Join(root, "notice.giztest.yaml"), "--parallel", "1", "--report", reportPath})
		runErr := command.ExecuteContext(ctx)
		if err := os.WriteFile(filepath.Join(directory, "runner.log"), output.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		report, readErr := os.ReadFile(reportPath)
		if runErr != nil || readErr != nil {
			t.Fatalf("tool wait notice Giztest failed: %v, report: %v\n%s\n%s", runErr, readErr, output.String(), report)
		}
		var parsed giztest.Report
		if err := json.Unmarshal(report, &parsed); err != nil {
			t.Fatal(err)
		}
		if parsed.Status != "passed" || len(parsed.Tasks) != 1 {
			t.Fatalf("incomplete tool wait notice Giztest: %s", report)
		}
		for _, step := range append(parsed.Tasks[0].Steps, parsed.Tasks[0].Cleanup...) {
			if step.Status != "passed" {
				t.Fatalf("step %s was %s", step.ID, step.Status)
			}
		}
		fixture.mu.Lock()
		rounds, searches := strings.Join(fixture.rounds, ","), fixture.searches
		fixture.mu.Unlock()
		// The second turn uses both search tools. The last turn calls the web tool twice.
		const wantRounds = "search,reply,web,search,reply,search,reply,web,web-reply,web,web-reply,web,web-reply"
		if webSearches := fixture.webSearches.Load(); rounds != wantRounds || searches != 3 || webSearches != 5 {
			t.Fatalf("unexpected fixture traffic: rounds=%s catalog searches=%d web searches=%d", rounds, searches, webSearches)
		}
		t.Logf("wait notices and immediate web search audio verified; evidence: %s", directory)
	})
}

// chat implements the streaming chat completions protocol used by the Volc
// adapter. The first round proposes the catalog search; the round carrying its
// result waits toolWaitNoticeSlowRound and then replies.
func (f *toolWaitNoticeFixture) chat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/api/v3/chat/completions" {
		http.NotFound(w, r)
		return
	}
	var request struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request); err != nil || len(request.Messages) == 0 {
		http.Error(w, "invalid model request", http.StatusBadRequest)
		return
	}
	message := request.Messages[len(request.Messages)-1]
	last := string(message.Content)
	answered := message.Role == "tool"
	// Hold the model round after the quick web lookup, then request the
	// catalog in a new round of the same turn.
	if answered && strings.Contains(last, "catalog lookup needed") {
		select {
		case <-time.After(toolWaitNoticeSlowRound):
		case <-r.Context().Done():
			return
		}
		answered = false
	}
	web := strings.Contains(last, "web search") || strings.Contains(last, "web fixture result")
	var mode, name string
	for _, tool := range request.Tools {
		if web && strings.HasPrefix(tool.Function.Description, "search_web from MCP source litelink") {
			mode, name = "web", tool.Function.Name
			break
		}
		if !web && strings.HasPrefix(tool.Function.Description, "search_catalog from MCP source litelink") {
			mode, name = "search", tool.Function.Name
		}
	}
	if name == "" {
		http.Error(w, "no search tool was offered", http.StatusBadRequest)
		return
	}
	var parts []map[string]any
	if answered {
		reply := "查到了。"
		if mode == "web" {
			if !strings.Contains(last, "web fixture result") {
				http.Error(w, "missing web tool result", http.StatusBadRequest)
				return
			}
			f.record("web-reply")
		} else {
			f.record("reply")
			select {
			case <-time.After(toolWaitNoticeSlowRound):
			case <-r.Context().Done():
				return
			}
			reply = "找到了。"
		}
		parts = []map[string]any{
			{"delta": map[string]any{"role": "assistant", "content": reply}, "finish_reason": nil},
			{"delta": map[string]any{}, "finish_reason": "stop"},
		}
	} else {
		arguments := `{"q":"小鸟飞飞"}`
		repeatWeb := false
		if mode == "web" {
			if strings.Contains(last, "web search followed by a catalog search") {
				arguments = `{"q":"before-catalog"}`
			} else if strings.Contains(last, "delayed web search") {
				arguments = `{"q":"delayed"}`
			} else if strings.Contains(last, "two web searches") {
				arguments = `{"q":"fast"}`
				repeatWeb = true
			} else if strings.Contains(last, "fast web search") {
				arguments = `{"q":"fast"}`
			} else {
				http.Error(w, "unexpected web search request", http.StatusBadRequest)
				return
			}
		}
		f.record(mode)
		calls := []map[string]any{{
			"index": 0, "id": "call-" + mode, "type": "function",
			"function": map[string]any{"name": name, "arguments": arguments},
		}}
		if repeatWeb {
			calls = append(calls, map[string]any{
				"index": 1, "id": "call-search-second", "type": "function",
				"function": map[string]any{"name": name, "arguments": `{"q":"fast"}`},
			})
		}
		parts = []map[string]any{
			{"delta": map[string]any{"role": "assistant", "tool_calls": calls}, "finish_reason": nil},
			{"delta": map[string]any{}, "finish_reason": "tool_calls"},
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, part := range parts {
		data, err := json.Marshal(map[string]any{"id": "tool-wait-notice", "object": "chat.completion.chunk", "model": "doubao-seed-2-1-lite-260915", "choices": []any{part}})
		if err != nil {
			return
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return
		}
		w.(http.Flusher).Flush()
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

func (f *toolWaitNoticeFixture) record(round string) {
	f.mu.Lock()
	f.rounds = append(f.rounds, round)
	f.mu.Unlock()
}
