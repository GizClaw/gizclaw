package agenthost

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/apitypes"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/internal/toolkittest"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/runtime/toolcatalog"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/runtime/toolkit"
	"github.com/GizClaw/gizclaw-go/pkgs/giztools"
	"github.com/google/jsonschema-go/jsonschema"
)

func TestH106WebSearchOnWire(t *testing.T) {
	server := toolkittest.New(t)
	var schema jsonschema.Schema
	const rawSchema = `{
		"type":"object", "additionalProperties":false, "required":["query","search_type","count"],
		"properties":{
			"query":{"type":"string"}, "search_type":{"type":"string","enum":["web"]},
			"count":{"type":"integer","enum":[3]},
			"time_range":{"anyOf":[{"type":"string","enum":["OneDay","OneWeek"]},{"type":"null"}]}
		}
	}`
	if err := json.Unmarshal([]byte(rawSchema), &schema); err != nil {
		t.Fatal(err)
	}
	resource := toolkit.Tool{
		ID: "h106-voice-web-search", InvokeName: "h106_voice_web_search", Enabled: true,
		Type: toolkit.ToolTypeHTTPRequest, InputSchema: schema,
		HTTP: &toolkit.HTTPRequest{
			URL: "https://tools.example/search", Method: "POST", Auth: toolkit.HTTPAuth{Method: "none"},
			Timeout: time.Second, MaxResponseBytes: 1024,
		},
	}
	for _, key := range []string{"query", "search_type", "count", "time_range"} {
		resource.HTTP.Body = append(resource.HTTP.Body, toolkit.HTTPArgumentBinding{ArgumentPointer: "/" + key, Target: "/" + key, Required: key != "time_range"})
	}
	stored := putAgentHostTool(t, server, resource)
	ctx := toolTestContext(t, map[string]string{"web.search": stored.ID, "other": stored.ID})
	var calls int
	var body map[string]any
	transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		body = nil
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
	})
	invoker := prepareAliasTestInvoker(&testToolkitInvoker{
		Builder: &toolkit.Builder{Tools: server},
		Request: toolkit.BuildRequest{AllowedTools: []string{stored.ID}},
		HTTP:    giztools.HTTPExecutor{Transport: transport},
	})
	defs, err := invoker.ResolveTools(ctx)
	if err != nil || len(defs) != 2 {
		t.Fatalf("tools=%v, err=%v", defs, err)
	}
	for _, d := range defs {
		want := schema.Required
		if d.Alias == "web.search" {
			want = []string{"query"}
		}
		if !slices.Equal(d.Argument.Required, want) {
			t.Fatalf("%s requires %v", d.Alias, d.Argument.Required)
		}
	}
	for _, tc := range []struct{ args, want string }{
		{`{"query":"天气"}`, ""}, {`{"query":"天气","time_range":""}`, ""}, {`{"query":"天气","time_range":"null"}`, ""},
		{`{"query":"天气","count":3,"time_range":null}`, ""}, {`{"query":"天气","search_type":"web","time_range":"OneDay"}`, "OneDay"},
	} {
		before := calls
		result, err := invoker.InvokeTool(ctx, "web_search", json.RawMessage(tc.args))
		if err != nil || calls != before+1 || body["query"] != "天气" || body["search_type"] != "web" || body["count"] != float64(3) {
			t.Fatalf("input=%s body=%v reply=%s err=%v", tc.args, body, result, err)
		}
		if v, ok := body["time_range"]; ok != (tc.want != "") || ok && v != tc.want {
			t.Fatalf("time_range=%v, want %q", body, tc.want)
		}
	}
	before := calls
	for _, args := range []string{`{}`, `{"query":"x","search_type":"image"}`, `{"query":"x","count":4}`, `{"query":"x","count":null}`, `{"query":"x","time_range":"yesterday"}`, `{"query":"x","time_range":false}`, `{"query":"x","count":4,"count":3}`, `{"query":"x","bad":0}`, `{}{}`} {
		result, err := invoker.InvokeTool(ctx, "web_search", json.RawMessage(args))
		if err != nil || !strings.Contains(string(result), "invalid_arguments") || calls != before {
			t.Fatalf("unexpected call %q, %s %v", args, result, err)
		}
	}
	if result, err := invoker.InvokeTool(ctx, "other", json.RawMessage(`{"query":"test"}`)); err != nil || !strings.Contains(string(result), "invalid_arguments") || calls != before {
		t.Fatal("other alias inherited search defaults")
	}
}

type switchDevices struct {
	targets []string
	err     error
	calls   int
}

func (d *switchDevices) SwitchWorkflows(context.Context, string) ([]string, error) {
	return d.targets, d.err
}
func (*switchDevices) Inspect(context.Context, string, apitypes.RuntimeProfile, toolcatalog.Tool) (toolcatalog.Availability, error) {
	return toolcatalog.Availability{Supported: true, Online: true}, nil
}
func (d *switchDevices) Invoke(ctx context.Context, _ string, _ apitypes.RuntimeProfile, tool toolcatalog.Tool, _ json.RawMessage) (json.RawMessage, error) {
	if err := tool.Authorize(ctx); err != nil {
		return nil, err
	}
	d.calls++
	return json.RawMessage(`{"ok":true}`), nil
}

func TestModelSwitchRechecksOwnedWorkflows(t *testing.T) {
	devices := &switchDevices{targets: []string{"story", "chat", "story", "foreign"}}
	bindings := map[string]apitypes.RuntimeProfileToolBinding{
		"workflow.switch": {ClientTool: &apitypes.RuntimeProfileClientTool{Name: "run.workspace.set"}, I18n: map[string]apitypes.RuntimeProfileI18nText{"zh-CN": {DisplayName: "切换"}}},
		"music.play":      {ClientTool: &apitypes.RuntimeProfileClientTool{Name: "audioplayer.play"}},
	}
	profile := apitypes.RuntimeProfile{Id: "p", Spec: apitypes.RuntimeProfileSpec{Resources: apitypes.RuntimeProfileResources{Tools: &bindings},
		Workflows: apitypes.RuntimeProfileWorkflows{"story": {ResourceId: "s"}, "chat": {ResourceId: "c"}, "missing": {ResourceId: "m"}}}}
	inv := ToolkitInvoker{Catalog: &toolcatalog.Catalog{Devices: devices}, Owner: func(context.Context) (string, error) { return "peer", nil },
		Scope: func(context.Context, string) (apitypes.RuntimeProfile, []string, error) {
			return profile, []string{"workflow.switch", "music.play"}, nil
		}}
	ctx := t.Context()
	defs, err := inv.ResolveTools(ctx)
	if err != nil || len(defs) != 2 {
		t.Fatalf("tools %v %v", defs, err)
	}
	sw := defs[1]
	values := sw.Argument.Properties["workflow_name"].Enum
	if sw.Name != "workflow_switch" || len(values) != 2 || values[0] != "chat" || values[1] != "story" || strings.Contains(sw.Description, "missing") {
		t.Fatalf("targets=%v description=%s", values, sw.Description)
	}
	call := func(arg string, want string) {
		t.Helper()
		out, err := inv.InvokeTool(ctx, "workflow_switch", json.RawMessage(arg))
		if err != nil || !strings.Contains(string(out), want) {
			t.Fatalf("result=%s %v, want %s", out, err, want)
		}
	}
	call(`{"workflow_name":"story"}`, "ok")
	devices.targets = []string{"chat"}
	call(`{"workflow_name":"story"}`, "invalid_arguments")
	call(`{"workspace_name":"private"}`, "invalid_arguments")
	for _, problem := range []error{nil, context.DeadlineExceeded} {
		devices.targets = nil
		devices.err = problem
		defs, err = inv.ResolveTools(ctx)
		if err != nil || len(defs) != 1 || defs[0].Alias != "music.play" {
			t.Fatalf("unexpected catalog %v %v", defs, err)
		}
		call(`{"workflow_name":"chat"}`, "unavailable")
	}
	if devices.calls != 1 || len(profile.Spec.Workflows) != 3 {
		t.Fatalf("calls=%d profile modified", devices.calls)
	}
}
