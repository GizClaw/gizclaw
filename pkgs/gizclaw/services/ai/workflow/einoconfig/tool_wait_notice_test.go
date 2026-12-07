package einoconfig

import (
	"fmt"
	"testing"

	genxeino "github.com/GizClaw/gizclaw-go/pkgs/genx/transformers/eino"
)

func TestPublicToolWaitNoticeScopeMapsAndValidates(t *testing.T) {
	spec := func(scope string) string {
		return fmt.Sprintf(`{"audio_input":"asr","graph":{
		"name":"notice","compile":{"node_trigger_mode":"any_predecessor"},
		"state":{"fields":[{"name":"reply","type":"string","merge":"replace"}]},
		"nodes":[{"id":"dialogue","type":"chat_model","model":"native",
			"inputs":{"messages":{"from":"input.messages"}},"outputs":{"text":"reply"},
			"tool_wait_notice":{"tool_alias":"litelink.call_tool.search_catalog","delay_ms":1000,"messages":["我先找找。"]%s}}],
		"edges":[{"from":"start","to":"dialogue"},{"from":"dialogue","to":"end"}],"branches":[],
		"outputs":[{"node":"dialogue","field":"reply","name":"assistant","mime_type":"text/plain","primary":true}]
	}}`, scope)
	}
	for _, scenario := range []struct {
		field string
		want  genxeino.ToolWaitNoticeScope
	}{
		{field: "", want: ""},
		{field: `,"scope":"call"`, want: genxeino.ToolWaitNoticeScopeCall},
		{field: `,"scope":"turn"`, want: genxeino.ToolWaitNoticeScopeTurn},
	} {
		public := decodeSpec(t, spec(scenario.field))
		if err := Validate(public); err != nil {
			t.Fatalf("%s: %v", scenario.field, err)
		}
		graph, err := MapGraph(public.Graph)
		if err != nil {
			t.Fatal(err)
		}
		if notice := graph.Nodes[0].ChatModel.ToolWaitNotice; notice == nil || notice.Scope != scenario.want {
			t.Fatalf("%s mapped to %#v", scenario.field, notice)
		}
	}
	if err := Validate(decodeSpec(t, spec(`,"scope":"round"`))); err == nil {
		t.Fatal("unknown tool_wait_notice scope was accepted")
	}
}
