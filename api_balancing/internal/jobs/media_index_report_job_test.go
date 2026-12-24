package jobs

import (
	"testing"

	"frameworks/api_balancing/internal/control"
)

// A rebuilt index that replaces one MistServer rejected is stored by the node that built it; when another
// node has to run the job, that node may hold a copy of the rejected index and rebuilds it forced.
func TestReportedIndexJobForcedOnlyForAReplacedIndexOnAnotherNode(t *testing.T) {
	replaced := control.ReportedMediaIndex{NodeID: "node-1", ReplacesIndex: true}
	if reportedIndexJobForced(replaced, "node-1") {
		t.Fatal("the reporting node, which holds the rebuilt index, was asked to rebuild it again")
	}
	if !reportedIndexJobForced(replaced, "") {
		t.Fatal("another node may report its copy of the rejected index as current")
	}
	if reportedIndexJobForced(control.ReportedMediaIndex{NodeID: "node-1"}, "") {
		t.Fatal("a newer index was rebuilt forced")
	}
}
