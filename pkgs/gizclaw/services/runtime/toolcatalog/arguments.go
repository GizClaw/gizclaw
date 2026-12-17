package toolcatalog

import (
	"reflect"
	"regexp"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
)

// ArgumentError describes top-level field mismatches in a well-formed object.
// Never expose validator diagnostics, which can include argument values.
type ArgumentError struct {
	Missing     []string
	Unsupported []string
}

func (*ArgumentError) Error() string { return "Tool arguments do not match input schema" }

var argumentName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]{0,63}$`)

func argumentError(schema *jsonschema.Schema, value map[string]any) *ArgumentError {
	failure := &ArgumentError{}
	for _, key := range schema.Required {
		if _, present := value[key]; !present && argumentName.MatchString(key) {
			failure.Missing = append(failure.Missing, key)
		}
	}
	// Only a false additionalProperties schema forbids undeclared keys.
	// A pattern can declare a field even when it is absent from properties.
	slices.Sort(failure.Missing)
	extra := schema.AdditionalProperties
	if extra == nil || extra.Not == nil || !reflect.ValueOf(*extra.Not).IsZero() {
		return failure
	}
	var patterns []*regexp.Regexp
	for pattern := range schema.PatternProperties {
		compiled, err := regexp.Compile(pattern)
		if err != nil {
			return failure
		}
		patterns = append(patterns, compiled)
	}
	for key := range value {
		if schema.Properties[key] != nil || !argumentName.MatchString(key) {
			continue
		}
		if !slices.ContainsFunc(patterns, func(pattern *regexp.Regexp) bool { return pattern.MatchString(key) }) {
			failure.Unsupported = append(failure.Unsupported, key)
		}
	}
	slices.Sort(failure.Unsupported)
	return failure
}
