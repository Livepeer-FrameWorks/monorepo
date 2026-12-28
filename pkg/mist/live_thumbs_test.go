package mist

import (
	"encoding/json"
	"reflect"
	"testing"
)

// Every live Thumbs process renders inconsequential; nothing else in the config changes, and its
// restart settings stay as they were.
func TestLiveThumbsInconsequential(t *testing.T) {
	raw := `[{"process":"AV","codec":"opus"},{"process":"AV","codec":"H264"},` +
		`{"process":"Thumbs","track_select":"video=lowres","restart_type":"backoff","restart_delay":5000},` +
		`{"process":"Thumbs","inconsequential":false}]`
	var before, after []map[string]any
	if err := json.Unmarshal([]byte(raw), &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(LiveThumbsInconsequential(raw)), &after); err != nil {
		t.Fatal(err)
	}
	for i := range before {
		if before[i]["process"] == "Thumbs" {
			if after[i]["inconsequential"] != true {
				t.Fatalf("live Thumbs %d gates READY: %v", i, after[i])
			}
			delete(after[i], "inconsequential")
			delete(before[i], "inconsequential")
		}
		if !reflect.DeepEqual(before[i], after[i]) {
			t.Fatalf("process %d changed: %v -> %v", i, before[i], after[i])
		}
	}
	const flagged = `[{"inconsequential":true,"process":"Thumbs"}]`
	if got := LiveThumbsInconsequential(flagged); got != flagged {
		t.Fatalf("an already inconsequential config was rewritten: %s", got)
	}
	if got := LiveThumbsInconsequential("not json"); got != "not json" {
		t.Fatalf("an unparsable config was rewritten: %s", got)
	}
}
