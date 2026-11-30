package mist

import (
	"encoding/json"
	"maps"
	"testing"
)

func TestIndexRules(t *testing.T) {
	var inventory map[string]any
	if err := json.Unmarshal([]byte(`{"capabilities":{"inputs":{
		"EBML":{"index":{"field":"version","version":9},"source_match":["/*.mkv","/*.WEBM","http://*.mkv","mkv-exec:*"]},
		"MP4":{"index":{"field":"mp4_input_version","version":5},"source_match":["/*.mp4","/*.mov"]},
		"TS":{"index":{"field":"ts_input_version","version":2},"source_match":"/*.ts"},
		"FLAC":{"source_match":["/*.flac"]},
		"Broken":{"index":{"field":"","version":3},"source_match":["/*.bad"]},
		"Zero":{"index":{"field":"version"},"source_match":["/*.zero"]}}}}`), &inventory); err != nil {
		t.Fatal(err)
	}
	ebml, mp4 := IndexRule{Field: "version", Version: 9}, IndexRule{Field: "mp4_input_version", Version: 5}
	want := map[string]IndexRule{"mkv": ebml, "webm": ebml, "mp4": mp4, "mov": mp4, "ts": {Field: "ts_input_version", Version: 2}}
	if got := IndexRules(inventory); !maps.Equal(got, want) {
		t.Fatalf("rules = %v, want %v", got, want)
	}
	if got := IndexRules(map[string]any{}); len(got) != 0 {
		t.Fatalf("rules without capabilities = %v", got)
	}
}
