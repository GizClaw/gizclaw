package einoconfig

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	genxeino "github.com/GizClaw/gizclaw-go/pkgs/genx/transformers/eino"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/apitypes"
)

func TestPublicToolWaitNoticeMapsAndValidates(t *testing.T) {
	spec := func(fields string) string {
		return fmt.Sprintf(`{"audio_input":"asr","graph":{
		"name":"notice","compile":{"node_trigger_mode":"any_predecessor"},
		"state":{"fields":[{"name":"reply","type":"string","merge":"replace"}]},
		"nodes":[{"id":"dialogue","type":"chat_model","model":"native",
			"inputs":{"messages":{"from":"input.messages"}},"outputs":{"text":"reply"},
			"tool_wait_notice":{"tool_alias":"litelink.call_tool.search_catalog","delay_ms":1000,"messages":["我先找找。"]%s}}],
		"edges":[{"from":"start","to":"dialogue"},{"from":"dialogue","to":"end"}],"branches":[],
		"outputs":[{"node":"dialogue","field":"reply","name":"assistant","mime_type":"text/plain","primary":true}]
	}}`, fields)
	}
	validateSchema := func(fields string) error {
		return apitypes.ValidateResourceJSON([]byte(`{
			"apiVersion":"gizclaw.admin/v1alpha1","kind":"Workflow","metadata":{"id":"notice"},
			"spec":{"driver":"eino","eino":` + spec(fields) + `}}`))
	}
	for _, scenario := range []struct {
		field   string
		want    genxeino.ToolWaitNoticeScope
		aliases []string
	}{
		{field: "", want: ""},
		{field: `,"scope":"call"`, want: genxeino.ToolWaitNoticeScopeCall},
		{field: `,"scope":"turn"`, want: genxeino.ToolWaitNoticeScopeTurn},
		{
			field:   `,"scope":"turn","additional_tool_aliases":["web.search","books.search"]`,
			want:    genxeino.ToolWaitNoticeScopeTurn,
			aliases: []string{"web.search", "books.search"},
		},
	} {
		if err := validateSchema(scenario.field); err != nil {
			t.Fatalf("schema rejected %s: %v", scenario.field, err)
		}
		public := decodeSpec(t, spec(scenario.field))
		if err := Validate(public); err != nil {
			t.Fatalf("%s: %v", scenario.field, err)
		}
		graph, err := MapGraph(public.Graph)
		if err != nil {
			t.Fatal(err)
		}
		notice := graph.Nodes[0].ChatModel.ToolWaitNotice
		if notice == nil || notice.Scope != scenario.want || notice.ToolAlias != "litelink.call_tool.search_catalog" ||
			!slices.Equal(notice.AdditionalToolAliases, scenario.aliases) {
			t.Fatalf("%s mapped to %#v", scenario.field, notice)
		}
	}
	for _, aliases := range []string{`null`, `[]`, `[""]`, `["web.search","web.search"]`, `["` + strings.Repeat("a", 257) + `"]`} {
		if err := validateSchema(`,"additional_tool_aliases":` + aliases); err == nil {
			t.Fatalf("schema accepted invalid additional_tool_aliases: %s", aliases)
		}
	}
	for _, field := range []string{
		`,"scope":"round"`,
		`,"additional_tool_aliases":[]`,
		`,"additional_tool_aliases":["litelink.call_tool.search_catalog"]`,
		`,"additional_tool_aliases":["web.search","web.search"]`,
	} {
		if err := Validate(decodeSpec(t, spec(field))); err == nil {
			t.Fatalf("invalid tool_wait_notice accepted: %s", field)
		}
	}
}
