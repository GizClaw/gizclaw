package agenthost

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/runtime/toolcatalog"
)

func TestMCPArgumentFeedback(t *testing.T) {
	tool := toolcatalog.Tool{FunctionName: "mcp__test", Target: map[string]any{"name": "catalog"}}
	if err := json.Unmarshal([]byte(`{
		"type":"object", "properties":{"q":{"type":"string"}, "count":{"type":"integer"}},
		"required":["q","count"], "patternProperties":{"^opt_":{"type":"string"}}, "additionalProperties":false
	}`), &tool.Schema); err != nil {
		t.Fatal(err)
	}
	reject := func(args string, history genx.ToolConversation) string {
		t.Helper()
		err := toolcatalog.ValidateArguments(tool, json.RawMessage(args))
		if err == nil {
			t.Fatalf("expected local rejection for %s", args)
		}
		response := mcpArgumentFeedback(genx.WithToolConversation(t.Context(), history), tool, err)
		var result struct {
			Error struct{ Code, Message string }
		}
		if json.Unmarshal(response, &result) != nil || result.Error.Code != "invalid_arguments" ||
			strings.Contains(string(response), "private-value") || strings.Contains(string(response), "unsafe key") {
			t.Fatalf("bad feedback %s", response)
		}
		return string(response)
	}
	const bad = `{"z":"private-value","unsafe key":0,"album_id":"private-value","opt_lang":"zh"}`
	first := reject(bad, genx.ToolConversation{})
	for _, want := range []string{"Missing required parameter count (integer)", "Missing required parameter q (string)", "Remove album_id", "Remove z", "Supported parameters for catalog: count, q."} {
		if !strings.Contains(first, want) {
			t.Fatalf("expected %q in %s", want, first)
		}
	}
	if strings.Contains(first, "opt_lang") || strings.Index(first, "Remove z") < strings.Index(first, "Remove album_id") {
		t.Fatalf("unexpected field order or pattern handling %s", first)
	}
	history := genx.ToolConversation{Messages: []genx.ToolConversationMessage{{Role: "tool", Name: tool.FunctionName, Content: first}}}
	if !strings.Contains(reject(`{"album_id":7,"z":8}`, history), "Stop retrying") {
		t.Fatal("missed repeated field mismatch in this continuation")
	}
	history.ContinuationStart = 1
	if reject(bad, history) != first {
		t.Fatal("a prior turn changed the feedback")
	}
	history.ContinuationStart = 0
	history.Messages[0].Name = "different_tool"
	if reject(bad, history) != first {
		t.Fatal("another tool changed the feedback")
	}
	for _, invalid := range []string{`{"q":null,"count":1}`, `{"q":"private-value","q":"duplicate"}`, `[]`, `{"q":`, `{}{}`} {
		result := reject(invalid, genx.ToolConversation{})
		if strings.Contains(result, "Missing required") || strings.Contains(result, "Remove ") {
			t.Fatalf("misleading feedback %s", result)
		}
	}
	nullFirst := reject(`{"q":null,"count":1}`, genx.ToolConversation{})
	nullHistory := genx.ToolConversation{Messages: []genx.ToolConversationMessage{{Role: "tool", Name: tool.FunctionName, Content: nullFirst}}}
	if !strings.Contains(reject(`{"q":null,"count":1}`, nullHistory), "Stop retrying") {
		t.Fatal("missed repeated non-field argument rejection in this continuation")
	}
	tool.Schema.AdditionalProperties = nil
	result := reject(`{"extra":"private-value","count":3}`, genx.ToolConversation{})
	if strings.Contains(result, "extra") || !strings.Contains(result, "Missing required parameter q") {
		t.Fatalf("open schema feedback %s", result)
	}
}

func TestCatalogArgumentFeedbackIncludesFieldsNullGuidanceAndRepeatHint(t *testing.T) {
	tool := toolcatalog.Tool{Alias: "web.search", FunctionName: "web_search", Source: "http_request"}
	if err := json.Unmarshal([]byte(`{
		"type":"object", "properties":{"query":{"type":"string"}, "time_range":{"type":"string"}},
		"required":["query"], "additionalProperties":false
	}`), &tool.Schema); err != nil {
		t.Fatal(err)
	}
	err := toolcatalog.ValidateArguments(tool, json.RawMessage(`{"q":"private-secret"}`))
	if err == nil {
		t.Fatal("expected validation failure")
	}
	first := string(catalogArgumentFeedback(t.Context(), tool, err))
	for _, want := range []string{
		"The selected tool is web.search.",
		"Missing required parameter query (string).",
		"The parameter q is not supported by web.search. Remove q entirely.",
		"Supported parameters for web.search: query, time_range.",
		"null is an explicit value, not omission",
		"Do not guess a replacement value or target",
	} {
		if !strings.Contains(first, want) {
			t.Fatalf("expected %q in %s", want, first)
		}
	}
	if strings.Contains(first, "private-secret") {
		t.Fatalf("feedback leaked argument value: %s", first)
	}
	history := genx.ToolConversation{Messages: []genx.ToolConversationMessage{{Role: "tool", Name: tool.FunctionName, Content: first}}}
	second := string(catalogArgumentFeedback(genx.WithToolConversation(t.Context(), history), tool, err))
	if !strings.Contains(second, "Stop retrying") {
		t.Fatalf("expected repeat hint in %s", second)
	}
}
