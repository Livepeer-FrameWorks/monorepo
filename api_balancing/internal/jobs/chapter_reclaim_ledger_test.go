package jobs

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/DATA-DOG/go-sqlmock"
)

// A chapter dispatched before attempts recorded source_max_sequence proves no
// segment held, so reclaim keeps its whole source. While every segment it
// owns is in storage it is finalized again, so its next version records its
// provenance and its source can be reclaimed.
func TestChapterReclaimFinalizesAgainAChapterWithoutSourceProvenance(t *testing.T) {
	mock := withControlDB(t)
	s := &ChapterReclaimSweep{db: control.GetDB(), logger: logging.NewLogger()}
	var asked []string
	s.requeueUnprovenanced = func(_ context.Context, tenantID, dvrHash, chapterID string) ([]control.ResetChapter, error) {
		asked = append(asked, tenantID+"/"+dvrHash+"/"+chapterID)
		return []control.ResetChapter{{ChapterID: chapterID}}, nil
	}
	mock.ExpectQuery(`name: GetChapterParentDVR`).WithArgs("dvr-1").WillReturnRows(reclaimParentRow("node-1"))

	c := control.DVRChapterRow{ChapterID: "ch-1", ArtifactHash: "dvr-1", StartMs: 0, EndMs: 9000, State: "frozen"}
	settled, err := s.chapterSourceSettled(context.Background(), c)
	if err != nil || settled {
		t.Fatalf("settled=%v err=%v for a chapter without provenance that is finalized again, want false", settled, err)
	}
	if !slices.Equal(asked, []string{"tenant-1/dvr-1/ch-1"}) {
		t.Fatalf("requeue asked for %v", asked)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

type fakeObjectChecker struct {
	objects map[string]bool
	failing map[string]bool
	looked  []string
}

func (f *fakeObjectChecker) Exists(_ context.Context, key string) (bool, error) {
	f.looked = append(f.looked, key)
	if f.failing[key] {
		return false, errors.New("storage unavailable")
	}
	return f.objects[key], nil
}

// reclaimedRow is one reclaimed ListReclaimableDVRSegments row owned by frozen
// chapter ch-1, whose artifact spans [0, 6000) through sequence 1.
func reclaimedRows(rows ...[4]any) *sqlmock.Rows {
	out := sqlmock.NewRows(reclaimCandidateColumns)
	for _, r := range rows {
		seq := r[1].(int64)
		start := seq * 3000
		out.AddRow(r[0], "dvr/"+r[0].(string), seq, start, start+3000, time.Unix(0, 0),
			"reclaimed", r[2], true, "ch-1", r[3], int64(0), int64(6000), int64(1), "{}", nil, "node-1")
	}
	return out
}

// A reclaimed row claims both copies of its segment are gone and the chapter
// artifact holds it. The repair checks the rows that may break that against
// storage: one whose local delete was never acknowledged (upload_unfinished)
// and one the artifact provably lacks. An object that exists makes the row
// stored again; a missing one returns it to lost_local. A row reclaimed after
// its node acknowledged the delete and that the artifact holds is not looked
// up. Prod 2026-12: DVR 20261210153911076e9fc4489e7ff9 had 77 reclaimed rows
// while 73 of their objects were in S3.
func TestReclaimedSegmentRepairCorrectsRowsStorageContradicts(t *testing.T) {
	mock := withControlDB(t)
	objects := &fakeObjectChecker{objects: map[string]bool{"dvr/presumed.ts": true, "dvr/late.ts": true}}
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: control.GetDB(), Logger: logging.NewLogger(), S3Exists: objects})
	type restore struct{ tenant, dvr, stored, lost string }
	var restored []restore
	s.restoreMisreclaimed = func(_ context.Context, tenantID, dvrHash string, stored, lost []string) (int64, error) {
		restored = append(restored, restore{tenantID, dvrHash, joinNames(stored), joinNames(lost)})
		return int64(len(stored) + len(lost)), nil
	}

	mock.ExpectQuery(`name: ListDVRsWithReclaimedSegmentsAfter`).WithArgs("", int32(misreclaimRepairPage)).
		WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "tenant_id"}).AddRow("dvr-1", "tenant-1"))
	mock.ExpectQuery(`LEFT JOIN LATERAL`).WithArgs("dvr-1", int64(1<<63-1), int64(-1<<63), statusSetArg{want: []string{"reclaimed"}}).
		WillReturnRows(reclaimedRows(
			[4]any{"held.ts", int64(0), "chapter_reclaim", "reclaimed"},
			[4]any{"presumed.ts", int64(1), "upload_unfinished", "reclaimed"},
			[4]any{"late.ts", int64(2), "upload_unfinished", "reclaimed"},
			[4]any{"gone.ts", int64(3), "chapter_reclaim", "reclaimed"},
		))

	s.repairMisreclaimedSegments(context.Background())

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(objects.looked, []string{"dvr/presumed.ts", "dvr/late.ts", "dvr/gone.ts"}) {
		t.Fatalf("looked up %v, want the presumed loss and the segments outside the artifact only", objects.looked)
	}
	want := []restore{{"tenant-1", "dvr-1", "presumed.ts,late.ts", "gone.ts"}}
	if !slices.Equal(restored, want) {
		t.Fatalf("restored %+v, want %+v", restored, want)
	}
	if s.repairAfter != "" {
		t.Fatalf("a short page must start the next pass from the first recording, cursor %q", s.repairAfter)
	}
}

// A failed storage lookup proves nothing: the row stays reclaimed and the
// recording is checked again on the next pass.
func TestReclaimedSegmentRepairRetriesAFailedLookup(t *testing.T) {
	mock := withControlDB(t)
	objects := &fakeObjectChecker{failing: map[string]bool{"dvr/presumed.ts": true}}
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: control.GetDB(), Logger: logging.NewLogger(), S3Exists: objects})
	s.repairAfter = "dvr-0"
	s.restoreMisreclaimed = func(context.Context, string, string, []string, []string) (int64, error) {
		t.Fatal("a row whose lookup failed was corrected")
		return 0, nil
	}
	mock.ExpectQuery(`name: ListDVRsWithReclaimedSegmentsAfter`).WithArgs("dvr-0", int32(misreclaimRepairPage)).
		WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "tenant_id"}).AddRow("dvr-1", "tenant-1"))
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WillReturnRows(reclaimedRows([4]any{"presumed.ts", int64(1), "upload_unfinished", "reclaimed"}))

	s.repairMisreclaimedSegments(context.Background())

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if s.repairAfter != "dvr-0" {
		t.Fatalf("cursor moved to %q past a recording whose lookup failed", s.repairAfter)
	}
}

// Every replica runs the reclaim sweep; only the cell leader looks objects up.
// The follower has no database here, so any query would panic.
func TestReclaimedSegmentRepairRunsOnTheLeaderOnly(t *testing.T) {
	objects := &fakeObjectChecker{}
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{
		Logger: logging.NewLogger(), S3Exists: objects, IsLeader: func() bool { return false },
	})
	s.repairMisreclaimedSegments(context.Background())
	if len(objects.looked) != 0 {
		t.Fatalf("a follower looked up %v", objects.looked)
	}
}

func joinNames(names []string) string { return strings.Join(names, ",") }
