package responsesreview

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
)

// Preflight the strict-output constraints on claim schemas before sending any
// source. Never silently close an open schema, change optional fields or drop
// constraints. The provider remains authoritative for model-specific limits.
func strictObjectSchema(raw jsontext.Value) (jsontext.Value, bool) {
	var root map[string]any
	if len(raw) > 256<<10 || json.Unmarshal(raw, &root) != nil || root["type"] != "object" {
		return nil, false
	}
	// ReviewChanges.OutputSchema includes this dialect declaration for Claude.
	// Responses accepts the strict subset, not a dialect selector. Strip only
	// the known root annotation, preserving nested values and number precision.
	if dialect, ok := root["$schema"]; ok {
		if dialect != "http://json-schema.org/draft-07/schema#" {
			return nil, false
		}
		delete(root, "$schema")
		var fields map[string]jsontext.Value
		if json.Unmarshal(raw, &fields) != nil {
			return nil, false
		}
		delete(fields, "$schema")
		clean, err := json.Marshal(fields)
		if err != nil {
			return nil, false
		}
		raw = clean
	}
	return raw, strictSchema(root)
}

func strictSchema(value any) bool {
	schema, ok := value.(map[string]any)
	if !ok || len(schema) == 0 {
		return false
	}
	if (hasType(schema, "object") || schema["properties"] != nil || schema["additionalProperties"] != nil) && !closedObject(schema) {
		return false
	}
	if hasType(schema, "array") && schema["items"] == nil {
		return false
	}
	for key, child := range schema {
		if !strictKeyword(key, child) {
			return false
		}
	}
	return true
}

// A nullable field can declare e.g. ["object", "null"]. The non-null
// alternative must obey the same constraints as a single type.
func hasType(schema map[string]any, want string) bool {
	types, ok := schema["type"].([]any)
	if !ok {
		return schema["type"] == want
	}
	for _, typ := range types {
		if typ == want {
			return true
		}
	}
	return false
}

func strictKeyword(key string, child any) bool {
	switch key {
	case "items":
		return strictSchema(child)
	case "properties", "$defs":
		fields, ok := child.(map[string]any)
		if !ok {
			return false
		}
		for _, field := range fields {
			if !strictSchema(field) {
				return false
			}
		}
	case "anyOf":
		choices, ok := child.([]any)
		if !ok || len(choices) == 0 {
			return false
		}
		for _, choice := range choices {
			if !strictSchema(choice) {
				return false
			}
		}
	case "type", "title", "description", "required", "additionalProperties", "$ref", "enum",
		"pattern", "format", "multipleOf", "maximum", "minimum", "exclusiveMaximum", "exclusiveMinimum", "minItems", "maxItems":
		return true
	default:
		return false
	}
	return true
}

func closedObject(schema map[string]any) bool {
	properties, ok := schema["properties"].(map[string]any)
	if !ok || schema["additionalProperties"] != false {
		return false
	}
	required, ok := schema["required"].([]any)
	if !ok || len(required) != len(properties) {
		return false
	}
	seen := make(map[string]bool, len(required))
	for _, name := range required {
		key, ok := name.(string)
		if !ok || seen[key] || properties[key] == nil {
			return false
		}
		seen[key] = true
	}
	return true
}
