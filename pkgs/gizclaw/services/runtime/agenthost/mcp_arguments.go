package agenthost

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"

	"github.com/GizClaw/gizclaw-go/pkgs/genx"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/runtime/toolcatalog"
)

var mcpFeedbackName = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)
var feedbackFieldName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]{0,63}$`)

func mcpArgumentFeedback(ctx context.Context, tool toolcatalog.Tool, err error) json.RawMessage {
	return toolArgumentFeedback(ctx, tool, err, false)
}

func catalogArgumentFeedback(ctx context.Context, tool toolcatalog.Tool, err error) json.RawMessage {
	return toolArgumentFeedback(ctx, tool, err, true)
}

func toolArgumentFeedback(ctx context.Context, tool toolcatalog.Tool, err error, catalogStyle bool) json.RawMessage {
	name := feedbackToolName(tool, catalogStyle)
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
	if len(unsupported) > 0 {
		if allowed := supportedArgumentNames(tool); len(allowed) > 0 {
			message.WriteString(" Supported parameters for " + name + ": " + strings.Join(allowed, ", ") + ".")
		}
	}
	if len(missing) > limit || len(unsupported) > limit {
		message.WriteString(" Other field errors omitted. Check the entire schema.")
	}
	if len(missing)+len(unsupported) == 0 {
		message.WriteString(" Supply one valid JSON object with unique keys and the declared parameter types and constraints.")
	}
	if catalogStyle {
		message.WriteString(" Optional fields must be omitted when not requested; null is an explicit value, not omission. Do not guess a replacement value or target.")
	} else {
		message.WriteString(" Use only fields supported by this tool. Do not guess values or repeat the same invalid arguments.")
	}
	feedback := recoverableToolError("invalid_arguments", message.String())
	// Match only our own feedback for this function in the current continuation.
	// Corrected proposals always undergo normal validation and authorization.
	repeated := repeatedMCPFeedback(ctx, tool.FunctionName, string(feedback))
	if repeated {
		message.WriteString(" This error already occurred this turn. Stop retrying unless you can fix it. Ask for clarification if needed.")
		feedback = recoverableToolError("invalid_arguments", message.String())
	}
	slog.WarnContext(ctx, "agenthost: Tool arguments rejected", "tool_alias", tool.Alias, "source", tool.Source, "reason", "invalid_arguments", "missing_count", len(missing), "unsupported_count", len(unsupported), "repeated", repeated)
	return feedback
}

func feedbackToolName(tool toolcatalog.Tool, catalogStyle bool) string {
	if catalogStyle && mcpFeedbackName.MatchString(tool.Alias) {
		return tool.Alias
	}
	name, _ := tool.Target["name"].(string)
	if name == "" {
		name, _ = tool.Target["operation"].(string)
	}
	if !mcpFeedbackName.MatchString(name) {
		if mcpFeedbackName.MatchString(tool.Alias) {
			return tool.Alias
		}
		return tool.FunctionName
	}
	return name
}

func supportedArgumentNames(tool toolcatalog.Tool) []string {
	if len(tool.Schema.Properties) == 0 {
		return nil
	}
	const maxSupportedNames = 8
	names := make([]string, 0, len(tool.Schema.Properties))
	for key := range tool.Schema.Properties {
		if feedbackFieldName.MatchString(key) {
			names = append(names, key)
		}
	}
	slices.Sort(names)
	if len(names) > maxSupportedNames {
		names = names[:maxSupportedNames]
	}
	return names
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
