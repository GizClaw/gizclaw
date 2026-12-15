package eino

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	"github.com/GizClaw/gizclaw-go/pkgs/genx/internal/toolrun"
	"github.com/cloudwego/eino/schema"
	einojsonschema "github.com/eino-contrib/jsonschema"
)

func einoToolCatalog(ctx context.Context, invoker genx.ToolInvoker, wait *ToolWaitNotice, start *ToolStartNotice) ([]*schema.ToolInfo, []string, string, error) {
	if invoker == nil {
		return nil, nil, "", nil
	}
	definitions, err := toolrun.ResolveTools(ctx, invoker)
	if err != nil {
		return nil, nil, "", fmt.Errorf("eino: %w", err)
	}
	result := make([]*schema.ToolInfo, 0, len(definitions))
	var waitTools []string
	var startTool string
	for _, definition := range definitions {
		if wait != nil && wait.matches(definition.Alias) {
			waitTools = append(waitTools, definition.Name)
		}
		if start != nil && definition.Alias == start.ToolAlias {
			startTool = definition.Name
		}
		encoded, err := json.Marshal(definition.Argument)
		if err != nil {
			return nil, nil, "", fmt.Errorf("eino: encode tool %q schema: %w", definition.Name, err)
		}
		var params einojsonschema.Schema
		if err := json.Unmarshal(encoded, &params); err != nil {
			return nil, nil, "", fmt.Errorf("eino: convert tool %q schema: %w", definition.Name, err)
		}
		result = append(result, &schema.ToolInfo{
			Name:        definition.Name,
			Desc:        definition.Description,
			ParamsOneOf: schema.NewParamsOneOfByJSONSchema(&params),
		})
	}
	return result, waitTools, startTool, nil
}
