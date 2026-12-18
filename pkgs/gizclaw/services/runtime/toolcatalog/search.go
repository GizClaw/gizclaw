package toolcatalog

import (
	"encoding/json"
	"slices"
	"strings"
)

// The H106 search resource binds two required singleton enums to its POST
// body. Keep the stored schema authoritative if either constraint changes.
func (t Tool) fixedSearch() bool {
	if t.Alias != "web.search" || t.HTTP == nil || t.HTTP.ID != "h106-voice-web-search" {
		return false
	}
	required := t.HTTP.InputSchema.Required
	if !slices.Contains(required, "search_type") || !slices.Contains(required, "count") {
		return false
	}
	fields := t.HTTP.InputSchema.Properties
	mode, count := fields["search_type"], fields["count"]
	if mode == nil || count == nil || mode.Type != "string" || count.Type != "integer" || len(mode.Enum) != 1 || mode.Enum[0] != "web" || len(count.Enum) != 1 {
		return false
	}
	encoded, err := json.Marshal(count.Enum[0])
	return err == nil && string(encoded) == "3"
}

func (t *Tool) applySearchDefaults() {
	if !t.fixedSearch() {
		return
	}
	t.Schema.Required = slices.DeleteFunc(slices.Clone(t.Schema.Required), func(key string) bool { return key == "search_type" || key == "count" })
}

// ModelArguments prepares a model proposal for verification and dispatch.
// Reject duplicate keys before deriving defaults and validate the effective
// arguments against the original HTTP schema, including any explicit overrides.
func (t Tool) ModelArguments(args json.RawMessage) (json.RawMessage, error) {
	if !t.fixedSearch() {
		return args, ValidateArguments(t, args)
	}
	value, err := argumentObject(args)
	if err != nil {
		return nil, err
	}
	t.Schema = t.HTTP.InputSchema
	for _, key := range []string{"search_type", "count"} {
		if _, provided := value[key]; !provided {
			value[key] = t.Schema.Properties[key].Enum[0]
		}
	}
	if t.Schema.Properties["time_range"] != nil && !slices.Contains(t.Schema.Required, "time_range") {
		v := value["time_range"]
		if s, isString := v.(string); v == nil || isString && (strings.TrimSpace(s) == "" || strings.TrimSpace(s) == "null") {
			delete(value, "time_range")
		}
	}
	if err := validateObject(t, value); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}
