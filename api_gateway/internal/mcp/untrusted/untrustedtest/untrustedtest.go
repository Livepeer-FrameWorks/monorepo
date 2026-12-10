// Package untrustedtest checks MCP results for tenant-authored text that is
// not inside an untrusted_user_content structure.
package untrustedtest

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"frameworks/api_gateway/internal/mcp/untrusted"
)

// ContainerKey is the JSON key every tenant-authored value must sit under.
const ContainerKey = untrusted.Key

// AssertMarked marshals result and fails t for every string containing marker
// that is not inside a ContainerKey object. It also fails when marker does not
// appear at all, so a fixture that never reached the output cannot pass.
func AssertMarked(t *testing.T, label string, result any, marker string) {
	t.Helper()
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("%s: marshal result: %v", label, err)
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("%s: decode result: %v", label, err)
	}
	var marked, unmarked []string
	walk(decoded, "$", false, marker, &marked, &unmarked)
	for _, path := range unmarked {
		t.Errorf("%s: tenant-authored text at %s is outside %s: %s", label, path, ContainerKey, raw)
	}
	if len(marked) == 0 && len(unmarked) == 0 {
		t.Errorf("%s: tenant-authored fixture text never reached the result: %s", label, raw)
	}
}

func walk(v any, path string, inside bool, marker string, marked, unmarked *[]string) {
	switch typed := v.(type) {
	case map[string]any:
		for key, child := range typed {
			if key == ContainerKey {
				container, isObject := child.(map[string]any)
				notice, isString := container["notice"].(string)
				if !isObject || !isString || strings.TrimSpace(notice) == "" {
					*unmarked = append(*unmarked, path+"."+key+" (no notice)")
				}
			}
			walk(child, path+"."+key, inside || key == ContainerKey, marker, marked, unmarked)
		}
	case []any:
		for i, child := range typed {
			walk(child, fmt.Sprintf("%s[%d]", path, i), inside, marker, marked, unmarked)
		}
	case string:
		if !strings.Contains(typed, marker) {
			return
		}
		if inside {
			*marked = append(*marked, path)
		} else {
			*unmarked = append(*unmarked, path)
		}
	}
}
