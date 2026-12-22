package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestBlocklistListingShowsHitsAndTheLastOne(t *testing.T) {
	var out bytes.Buffer
	writeBlocklistEntries(&out, []*commodorepb.BlocklistEntry{
		{Id: "entry-1", EntryType: "publisher_cidr", Value: "203.0.113.0/24", HitCount: 42, LastHitAt: timestamppb.New(time.Unix(1_700_000_000, 0))},
		{Id: "entry-2", EntryType: "email", Value: "a@example.com"},
	})
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], "HITS") || !strings.Contains(lines[0], "LAST HIT") {
		t.Fatalf("listing = %s", out.String())
	}
	if !strings.Contains(lines[1], " 42 ") || !strings.Contains(lines[1], "2023-11-14T22:13:20Z") {
		t.Errorf("hit entry = %s", lines[1])
	}
	if fields := strings.Fields(lines[2]); len(fields) < 5 || fields[3] != "0" || fields[4] != "-" {
		t.Errorf("unused entry = %s", lines[2])
	}
}
