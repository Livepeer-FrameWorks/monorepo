package mist

import (
	"path"
	"strings"
)

// IndexRule is how one media input versions the index (.dtsh) it writes: the
// index stores Version in Field of its inputLocalVars. An index of an older
// version is rebuilt from the media.
type IndexRule struct {
	Field   string
	Version int64
}

// IndexRules returns the index rule of each file extension (without the dot)
// that Mist's inputs advertise. An extension whose input advertises no rule is
// absent: its index has no version to compare.
func IndexRules(inventory map[string]any) map[string]IndexRule {
	rules := make(map[string]IndexRule)
	capabilities, ok := inventory["capabilities"].(map[string]any)
	if !ok {
		return rules
	}
	inputs, ok := capabilities["inputs"].(map[string]any)
	if !ok {
		return rules
	}
	for _, raw := range inputs {
		input, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		index, ok := input["index"].(map[string]any)
		if !ok {
			continue
		}
		field, hasField := index["field"].(string)
		version, hasVersion := index["version"].(float64)
		if !hasField || !hasVersion || field == "" || version < 1 {
			continue
		}
		matches, isList := input["source_match"].([]any)
		if !isList {
			matches = []any{input["source_match"]}
		}
		for _, rawMatch := range matches {
			match, isString := rawMatch.(string)
			// Only the plain file patterns name an extension: "/*.mkv".
			if !isString || !strings.HasPrefix(match, "/*.") {
				continue
			}
			if ext := strings.ToLower(strings.TrimPrefix(path.Ext(match), ".")); ext != "" {
				rules[ext] = IndexRule{Field: field, Version: int64(version)}
			}
		}
	}
	return rules
}
