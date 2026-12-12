package cmd

import (
	"strings"
	"testing"
	"time"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestAssetRetentionDeadlineAndReport(t *testing.T) {
	now := time.Date(2026, 12, 12, 1, 0, 0, 0, time.UTC)
	for _, value := range []string{"2027-01-03", "2027-01-03T02:00:00+02:00"} {
		deadline, err := parseAssetRetentionDeadline(value, now)
		if err != nil || deadline.Format(time.RFC3339) != "2027-01-03T00:00:00Z" {
			t.Fatalf("deadline %q = %s, %v", value, deadline, err)
		}
	}
	for _, value := range []string{"2026-12-11", "tomorrow", ""} {
		if _, err := parseAssetRetentionDeadline(value, now); err == nil {
			t.Fatalf("accepted deadline %q", value)
		}
	}
	result := &foghornpb.RetainAssetResponse{ArtifactHash: "chapter", ParentDvrHash: "parent", OperatorRetainUntil: timestamppb.New(now)}
	var report strings.Builder
	if err := writeAssetRetain(&report, result, false); err != nil || !strings.Contains(report.String(), "Parent DVR parent is also protected") {
		t.Fatalf("report: %s (%v)", report.String(), err)
	}
}
