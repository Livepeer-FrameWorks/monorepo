package control

import (
	"slices"
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A name a node lists twice is one candidate: two candidates of one name would
// make the commit refuse the whole repair.
func TestSegmentRepairListingKeepsOneFilePerName(t *testing.T) {
	names, files := segmentRepairListedFiles([]*ipcpb.DVRRepairFile{
		{SegmentName: "abc_1_7.ts", SizeBytes: 100},
		{SegmentName: "abc_1_8.ts", SizeBytes: 200},
		{SegmentName: "abc_1_7.ts", SizeBytes: 100},
		{SegmentName: "abc_1_9.ts", SizeBytes: 0},
	})
	if want := []string{"abc_1_7.ts", "abc_1_8.ts"}; !slices.Equal(names, want) {
		t.Fatalf("names %v, want %v", names, want)
	}
	if len(files) != 2 || files[0].Name != "abc_1_7.ts" || files[0].Size != 100 || files[1].Name != "abc_1_8.ts" {
		t.Fatalf("files %+v, want one abc_1_7.ts and one abc_1_8.ts", files)
	}
}
