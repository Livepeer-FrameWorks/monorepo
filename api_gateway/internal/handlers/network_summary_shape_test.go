package handlers

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

// summaryShapePath is the explorer's copy of the /v1/network/summary JSON shape. The explorer's typed fixtures are
// checked against it, so a change to the response type has to be carried to the explorer in the same change.
var summaryShapePath = filepath.Join("..", "..", "..", "packages", "map-core", "testdata", "network-summary-shape.json")

// jsonShape lists every field path of a decoded JSON value with its JSON type; array elements share the path
// suffix "[]".
func jsonShape(value any, path string, out map[string]string) {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			next := key
			if path != "" {
				next = path + "." + key
			}
			jsonShape(child, next, out)
		}
	case []any:
		for _, child := range v {
			jsonShape(child, path+"[]", out)
		}
	case string:
		out[path] = "string"
	case float64:
		out[path] = "number"
	case bool:
		out[path] = "boolean"
	case nil:
		out[path] = "null"
	}
}

func TestNetworkSummaryShapeMatchesExplorerCopy(t *testing.T) {
	// The 24h demo response carries every optional field, so its shape is the full contract.
	rec := serveNetworkSummary(t, nil, "/v1/network/summary?window=24h", http.Header{"X-Demo-Mode": {"true"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var body any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	shape := map[string]string{}
	jsonShape(body, "", shape)
	keys := make([]string, 0, len(shape))
	for key := range shape {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	ordered := make([][2]string, 0, len(keys))
	for _, key := range keys {
		ordered = append(ordered, [2]string{key, shape[key]})
	}
	got, err := json.MarshalIndent(ordered, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if os.Getenv("UPDATE_SUMMARY_SHAPE") == "1" {
		if writeErr := os.WriteFile(summaryShapePath, got, 0o644); writeErr != nil {
			t.Fatal(writeErr)
		}
		return
	}
	raw, err := os.ReadFile(summaryShapePath)
	if err != nil {
		t.Fatalf("read %s: %v (run with UPDATE_SUMMARY_SHAPE=1)", summaryShapePath, err)
	}
	// The file is compared as data because the repository's formatter rewrites its layout.
	var want [][2]string
	if err = json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("parse %s: %v", summaryShapePath, err)
	}
	if !reflect.DeepEqual(ordered, want) {
		t.Fatalf("summary JSON shape differs from %s; carry the change to packages/map-core/network-summary.ts and the explorer fixtures, then run with UPDATE_SUMMARY_SHAPE=1\ngot:\n%s", summaryShapePath, got)
	}
}
