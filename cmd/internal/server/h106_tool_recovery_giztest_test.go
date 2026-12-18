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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	giztestcmd "github.com/GizClaw/gizclaw-go/cmd/internal/commands/giztest"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/apitypes"
	"github.com/GizClaw/gizclaw-go/pkgs/giztest"
	"github.com/GizClaw/gizclaw-go/sdk/go/gizcli"
	"github.com/GizClaw/gizclaw-go/sdk/go/gizcli/adminresource"
	"github.com/goccy/go-yaml"
	"github.com/gorilla/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestH106ToolRecoveryGiztest runs the production audio, WebRTC, Workspace,
// Eino, HTTP and MCP paths. Local providers deliberately return proposals
// that cannot be induced reliably by prompts against a live model.
func TestH106ToolRecoveryGiztest(t *testing.T) {
	f := &recoveryFixture{t: t}
	provider := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(provider.Close)
	useLocalSpeechSocket(t, provider)
	catalog := mcp.NewServer(&mcp.Implementation{Name: "catalog", Version: "1"}, nil)
	mcp.AddTool(catalog, &mcp.Tool{Name: "search_catalog", Description: "Look up a named album."}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		Q string `json:"q"`
	}) (*mcp.CallToolResult, any, error) {
		if in.Q != "动物律动" {
			t.Errorf("unexpected album query %q", in.Q)
		}
		f.searches.Add(1)
		return nil, map[string]string{"album": "animal-dance"}, nil
	})
	remote := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return catalog }, &mcp.StreamableHTTPOptions{JSONResponse: true, Stateless: true}))
	t.Cleanup(remote.Close)
	withPeerControlTransport(t, 8, 2*time.Minute, f, func(ctx context.Context, _ *gizclaw.Server, admin *gizcli.Client, _, edgeURL string) {
		root := filepath.Join("..", "..", "..", "tests", "gizclaw-e2e", "testdata", "h106-tool-recovery")
		raw, err := os.ReadFile(filepath.Join(root, "resources.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		const token = "local-h106-tool-recovery"
		raw = []byte(strings.NewReplacer("FIXTURE_ENDPOINT", provider.URL, "FIXTURE_MCP", remote.URL, "FIXTURE_TOKEN", token).Replace(string(raw)))
		data, err := yaml.YAMLToJSON(raw)
		if err != nil {
			t.Fatal(err)
		}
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
		dir := os.Getenv("GIZCLAW_H106_RECOVERY_EVIDENCE")
		if dir == "" {
			dir = t.TempDir()
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		report := filepath.Join(dir, "report.json")
		cmd := giztestcmd.NewCmd()
		var log bytes.Buffer
		cmd.SetOut(&log)
		cmd.SetErr(&log)
		cmd.SetArgs([]string{"run", filepath.Join(root, "voice.giztest.yaml"), "--report", report})
		runErr := cmd.ExecuteContext(ctx)
		b, err := os.ReadFile(report)
		if err != nil {
			t.Fatalf("no report: %v %v %s", err, runErr, log.String())
		}
		var result giztest.Report
		if err := json.Unmarshal(b, &result); err != nil {
			t.Fatal(err)
		}
		if runErr != nil || result.Status != "passed" || len(result.Tasks) != 1 {
			t.Fatalf("voice Giztest: %v %s %s", runErr, log.String(), b)
		}
		task := result.Tasks[0]
		if len(task.Steps) != 18 || len(task.Cleanup) != 2 || f.spoken.Load() != 5 || f.rounds.Load() != 20 || f.web.Load() != 1 || f.searches.Load() != 1 {
			t.Fatalf("steps=%d cleanup=%d spoken=%d rounds=%d web=%d MCP=%d", len(task.Steps), len(task.Cleanup), f.spoken.Load(), f.rounds.Load(), f.web.Load(), f.searches.Load())
		}
	})
}

type recoveryFixture struct {
	t                             *testing.T
	spoken, rounds, web, searches atomic.Int32
}

func (f *recoveryFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	var body map[string]any
	defer req.Body.Close()
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	if req.URL.String() != "https://giztest.invalid/search" || req.Method != "POST" || len(body) != 3 || body["Query"] != "上海天气" || body["SearchType"] != "web" || body["Count"] != float64(3) {
		f.t.Errorf("unexpected web request %s %v", req.URL.Path, body)
	}
	f.web.Add(1)
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"weather":"sunny"}`))}, nil
}

func (f *recoveryFixture) serve(w http.ResponseWriter, r *http.Request) {
	if websocket.IsWebSocketUpgrade(r) {
		serveSpeechRecognition(w, r, func(audio []byte) string {
			queries := []string{"切换到故事。", "帮我查一下上海天气。", "帮我找动物律动。", "再帮我查一个专辑。", "切换到故事。"}
			i := int(f.spoken.Add(1)) - 1
			if len(audio) == 0 || i >= len(queries) {
				f.t.Error("empty or unexpected audio turn")
				return ""
			}
			return queries[i]
		})
		return
	}
	switch r.URL.Path {
	case "/v1/t2a_v2":
		new(podcastProtocolFixture).speech(w, r)
	case "/api/v3/chat/completions":
		f.chat(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *recoveryFixture) chat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Messages []struct {
			Role    string
			Content json.RawMessage
		}
		Tools []struct {
			Function struct {
				Name, Description string
				Parameters        struct {
					Required   []string
					Properties map[string]struct{ Enum []any }
				}
			}
		}
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil || json.Unmarshal(raw, &req) != nil || len(req.Messages) == 0 {
		http.Error(w, "invalid model input", 400)
		return
	}
	round := f.rounds.Add(1)
	last := req.Messages[len(req.Messages)-1]
	var catalog string
	var aliases []any
	var required []string
	for _, tool := range req.Tools {
		fn := tool.Function
		switch fn.Name {
		case "workflow_switch":
			aliases = fn.Parameters.Properties["workflow_name"].Enum
			if round < 19 || !strings.Contains(fn.Description, "故事") {
				f.t.Error("incorrectly exposed workflow switch or missing target description")
			}
		case "web_search":
			required = fn.Parameters.Required
		default:
			if strings.HasPrefix(fn.Description, "search_catalog from MCP source litelink") {
				catalog = fn.Name
			}
		}
	}
	var wantAliases []any
	if round >= 19 {
		wantAliases = append(wantAliases, "story")
	}
	if round == 18 {
		if len(req.Tools) != 0 || !bytes.Contains(raw, []byte("tool call limit")) || f.searches.Load() != 1 {
			f.t.Error("exhausted turn must stop offering tools and preserve the prior success")
		}
	} else if !slices.Equal(aliases, wantAliases) || !slices.Equal(required, []string{"query"}) || catalog == "" {
		f.t.Errorf("round %d aliases=%v web required=%v catalog=%q", round, aliases, required, catalog)
	}
	delta := map[string]any{"role": "assistant"}
	finish := "stop"
	call := func(name, args string) {
		finish = "tool_calls"
		delta["tool_calls"] = []any{map[string]any{"index": 0, "id": fmt.Sprintf("call-%d", round), "type": "function", "function": map[string]any{"name": name, "arguments": args}}}
	}
	result := func(want, reply string) {
		if last.Role != "tool" || !strings.Contains(string(last.Content), want) {
			f.t.Errorf("round %d missing %q: %s", round, want, last.Content)
		}
		delta["content"] = reply
	}
	switch round {
	case 1, 19:
		call("workflow_switch", `{"workflow_name":"story"}`)
	case 2:
		result("unavailable", "还没有可用的故事程序。")
	case 3:
		call("web_search", `{"query":"上海天气","time_range":"null"}`)
	case 4:
		result("sunny", "上海今天晴。")
	case 5:
		call(catalog, `{"q":"never-echo`)
	case 6:
		if bytes.Contains(raw, []byte("never-echo")) || !bytes.Contains(raw, []byte("invalid JSON")) || !bytes.Contains(raw, []byte("invalid_arguments")) || f.searches.Load() != 0 {
			f.t.Error("malformed MCP arguments were sent or correction feedback was missing")
		}
		call(catalog, `{"q":"动物律动"}`)
	case 7:
		result("animal-dance", "找到了动物律动。")
	case 8, 9, 10, 11, 12, 13, 14, 15, 16, 17:
		// Keep proposing the wrong field even after receiving corrective feedback.
		if round > 8 && (last.Role != "tool" || !strings.Contains(string(last.Content), "invalid_arguments")) {
			f.t.Errorf("round %d did not reject the mismatched field", round)
		}
		call(catalog, `{"album_id":"wrong-field"}`)
	case 18:
		result("invalid_arguments", "这次没查到专辑。")
	case 20:
		result("{}", "已选择故事。")
	default:
		f.t.Errorf("unexpected model round %d", round)
		http.Error(w, "unexpected round", 400)
		return
	}
	writeToolChatStream(w, []map[string]any{{"delta": delta, "finish_reason": nil}, {"delta": map[string]any{}, "finish_reason": finish}})
}
