package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// validateToolArguments rejects keys that a tool's schema does not declare
// before its handler gets a chance to do work. Go's json.Unmarshal otherwise
// ignores unknown fields, which can turn a misspelled filter into a much wider
// query.
func validateToolArguments(tool string, schema any, raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return validateSchemaValue(tool, schema, raw, "")
}

func validateSchemaValue(tool string, schema any, raw json.RawMessage, path string) error {
	object, ok := schema.(map[string]any)
	if !ok {
		return nil
	}

	if properties, hasProperties := schemaProperties(object); hasProperties {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil // The handler reports malformed or non-object arguments.
		}
		for name, value := range fields {
			property, known := properties[name]
			if !known {
				if additional, present := object["additionalProperties"]; present {
					if allowed, isBool := additional.(bool); isBool && !allowed {
						return unknownParameterError(tool, path, name, properties)
					}
					// A schema such as env declares a map of arbitrary keys.
					continue
				}
				return unknownParameterError(tool, path, name, properties)
			}
			if err := validateSchemaValue(tool, property, value, joinParameterPath(path, name)); err != nil {
				return err
			}
		}
		return nil
	}

	items, hasItems := object["items"]
	if !hasItems {
		return nil
	}
	var values []json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil
	}
	for i, value := range values {
		if err := validateSchemaValue(tool, items, value, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return err
		}
	}
	return nil
}

func schemaProperties(schema map[string]any) (map[string]any, bool) {
	value, present := schema["properties"]
	if !present {
		return nil, false
	}
	properties, ok := value.(map[string]any)
	return properties, ok
}

func joinParameterPath(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

var parameterAliases = map[string]map[string]string{
	"find": {
		"glob":    "name",
		"pattern": "name",
		"query":   "name",
	},
}

func unknownParameterError(tool, path, name string, properties map[string]any) error {
	parameter := joinParameterPath(path, name)
	suggestion := suggestParameter(tool, path, name, properties)
	if suggestion == "" {
		return fmt.Errorf("unknown parameter %q; allowed parameters: %s", parameter, strings.Join(sortedParameterNames(properties), ", "))
	}
	hint := parameterHint(tool, path, suggestion, properties[suggestion])
	if hint != "" {
		return fmt.Errorf("unknown parameter %q; did you mean %q (%s)?", parameter, suggestion, hint)
	}
	return fmt.Errorf("unknown parameter %q; did you mean %q?", parameter, suggestion)
}

func suggestParameter(tool, path, name string, properties map[string]any) string {
	if path == "" {
		if aliases := parameterAliases[tool]; aliases != nil {
			if suggestion := aliases[strings.ToLower(name)]; suggestion != "" {
				if _, ok := properties[suggestion]; ok {
					return suggestion
				}
			}
		}
	}

	best, bestDistance := "", 1<<30
	for candidate := range properties {
		distance := levenshtein(strings.ToLower(name), strings.ToLower(candidate))
		if distance < bestDistance {
			best, bestDistance = candidate, distance
		}
	}
	if bestDistance <= 2 || (len(name) >= 6 && bestDistance <= len(name)/2) {
		return best
	}
	return ""
}

func sortedParameterNames(properties map[string]any) []string {
	names := make([]string, 0, len(properties))
	for name := range properties {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func parameterHint(tool, path, name string, schema any) string {
	if tool == "find" && path == "" && name == "name" {
		return "a glob matched against the basename"
	}
	object, ok := schema.(map[string]any)
	if !ok {
		return ""
	}
	description, _ := object["description"].(string)
	if description == "" {
		return ""
	}
	if before, _, found := strings.Cut(description, "Example:"); found {
		description = strings.TrimSpace(strings.TrimSuffix(before, "."))
	}
	if description == "" {
		return ""
	}
	return strings.ToLower(description[:1]) + description[1:]
}

func levenshtein(a, b string) int {
	if a == b {
		return 0
	}
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	previous := make([]int, len(b)+1)
	current := make([]int, len(b)+1)
	for j := range previous {
		previous[j] = j
	}
	for i := 1; i <= len(a); i++ {
		current[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 0
			if a[i-1] != b[j-1] {
				cost = 1
			}
			current[j] = minParameter(previous[j]+1, current[j-1]+1, previous[j-1]+cost)
		}
		previous, current = current, previous
	}
	return previous[len(b)]
}

func minParameter(values ...int) int {
	best := values[0]
	for _, value := range values[1:] {
		if value < best {
			best = value
		}
	}
	return best
}
