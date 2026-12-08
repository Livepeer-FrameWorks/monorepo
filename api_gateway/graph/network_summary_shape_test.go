package graph

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

// summaryShapePath is the explorer's copy of the networkSummary response shape. The explorer's typed fixtures are
// checked against it, so a change to the type or to the explorer's operation has to be carried to the explorer in the
// same change.
var summaryShapePath = filepath.Join("..", "..", "packages", "map-core", "testdata", "network-summary-shape.json")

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
	// The explorer sends GetNetworkSummary; the 24h demo result carries every nullable field, so its shape is the
	// full contract.
	document, err := os.ReadFile(filepath.Join(findRepoRoot(t), "pkg", "graphql", "operations", "queries", "GetNetworkSummary.gql"))
	if err != nil {
		t.Fatal(err)
	}
	resp, code, result := tryExecuteGraphQL(newPlaygroundTestServer(), string(document), map[string]any{"window": "LAST_24H"})
	if code != http.StatusOK || len(resp.Errors) > 0 {
		t.Fatalf("GetNetworkSummary = %d %s", code, result)
	}
	var body any
	if err = json.Unmarshal(resp.Data, &body); err != nil {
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
		t.Fatalf("networkSummary shape differs from %s; carry the change to packages/map-core/network-summary.ts and the explorer fixtures, then run with UPDATE_SUMMARY_SHAPE=1\ngot:\n%s", summaryShapePath, got)
	}
}
