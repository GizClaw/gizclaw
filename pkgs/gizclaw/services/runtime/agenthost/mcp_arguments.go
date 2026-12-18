package agenthost

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"strings"

	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/runtime/toolcatalog"
)

var mcpFeedbackName = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)

func mcpArgumentFeedback(ctx context.Context, tool toolcatalog.Tool, err error) json.RawMessage {
	name, _ := tool.Target["name"].(string)
	if name == "" {
		name, _ = tool.Target["operation"].(string)
	}
	if !mcpFeedbackName.MatchString(name) {
		name = tool.FunctionName
	}
	var message strings.Builder
	message.WriteString("The selected tool is " + name + ".")
	var missing, unsupported []string
	if fields, ok := errors.AsType[*toolcatalog.ArgumentError](err); ok {
		missing, unsupported = fields.Missing, fields.Unsupported
	}
	const limit = 6
	for _, key := range missing[:min(len(missing), limit)] {
		field := key
		if property := tool.Schema.Properties[key]; property != nil {
			switch property.Type {
			case "string", "integer", "number", "boolean", "object", "array", "null":
				field += " (" + property.Type + ")"
			}
		}
		message.WriteString(" Missing required parameter " + field + ". Supply " + key + " from the user request or a confirmed tool result.")
	}
	for _, key := range unsupported[:min(len(unsupported), limit)] {
		message.WriteString(" The parameter " + key + " is not supported by " + name + ". Remove " + key + " entirely.")
	}
	if len(missing) > limit || len(unsupported) > limit {
		message.WriteString(" Other field errors omitted. Check the entire schema.")
	}
	if len(missing)+len(unsupported) == 0 {
		message.WriteString(" Supply one valid JSON object with unique keys and the declared parameter types and constraints.")
	}
	message.WriteString(" Use only fields supported by this tool. Do not guess values or repeat the same invalid arguments.")
	feedback := recoverableToolError("invalid_arguments", message.String())
	// Match only our own feedback for this function in the current continuation.
	// Corrected proposals always undergo normal validation and authorization.
	repeated := len(missing)+len(unsupported) > 0 && repeatedMCPFeedback(ctx, tool.FunctionName, string(feedback))
	if repeated {
		message.WriteString(" This error already occurred this turn. Stop retrying unless you can fix it. Ask for clarification if needed.")
		feedback = recoverableToolError("invalid_arguments", message.String())
	}
	slog.WarnContext(ctx, "agenthost: Tool arguments rejected", "tool_alias", tool.Alias, "source", tool.Source, "reason", "invalid_arguments", "missing_count", len(missing), "unsupported_count", len(unsupported), "repeated", repeated)
	return feedback
}

func repeatedMCPFeedback(ctx context.Context, function, feedback string) bool {
	conversation, ok := genx.ToolConversationFromContext(ctx)
	if !ok || conversation.ContinuationStart < 0 || conversation.ContinuationStart >= len(conversation.Messages) {
		return false
	}
	for _, previous := range conversation.Messages[conversation.ContinuationStart:] {
		if previous.Role == "tool" && previous.Name == function && previous.Content == feedback {
			return true
		}
	}
	return false
}
