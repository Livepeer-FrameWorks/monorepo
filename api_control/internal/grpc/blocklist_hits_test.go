package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const otherBlockedEntryID = "70000000-0000-4000-8000-0000000000b2"

func TestReportBlocklistHitsAddsOneBatch(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	last := time.UnixMilli(1_700_000_000_123)
	mock.ExpectExec("AddBlocklistHits").
		WithArgs(`{"`+blockedEntryID+`","`+otherBlockedEntryID+`"}`, "{7,1}", "{1700000000123,1700000000000}").
		WillReturnResult(sqlmock.NewResult(0, 2))
	_, err := s.ReportBlocklistHits(context.Background(), &commodorepb.ReportBlocklistHitsRequest{Hits: []*commodorepb.BlocklistHit{
		{EntryId: otherBlockedEntryID, Count: 1, LastHitAt: timestamppb.New(time.Unix(1_700_000_000, 0))},
		{EntryId: blockedEntryID, Count: 4, LastHitAt: timestamppb.New(time.Unix(1_600_000_000, 0))},
		{EntryId: blockedEntryID, Count: 3, LastHitAt: timestamppb.New(last)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestReportBlocklistHitsRefusesInvalidBatches(t *testing.T) {
	s, _, done := newMockServer(t)
	defer done()
	now := timestamppb.Now()
	for name, hits := range map[string][]*commodorepb.BlocklistHit{
		"empty":    nil,
		"no entry": {{EntryId: "a-list", Count: 1, LastHitAt: now}},
		"no count": {{EntryId: blockedEntryID, LastHitAt: now}},
		"no time":  {{EntryId: blockedEntryID, Count: 1}},
		"too many": make([]*commodorepb.BlocklistHit, maxBlocklistHitBatch+1),
		"negative": {{EntryId: blockedEntryID, Count: -1, LastHitAt: now}},
	} {
		if _, err := s.ReportBlocklistHits(context.Background(), &commodorepb.ReportBlocklistHitsRequest{Hits: hits}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v, want InvalidArgument", name, err)
		}
	}
}

// Commodore's own refusals write nothing by themselves. They are stored by the
// periodic flush, and a named sign-up list, which is no entry, is not counted.
func TestCommodoreRefusalsAreStoredByTheFlush(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	for range 5 {
		s.observeBlocklistRefusal(blocklist.SignupCIDR, blocklistPointSignup, blockedEntryID, nil)
	}
	s.observeBlocklistRefusal(blocklist.SignupCIDR, blocklistPointSignupNetworkList, "shared-exits", nil)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec("AddBlocklistHits").WithArgs(`{"`+blockedEntryID+`"}`, "{5}", sqlmock.AnyArg()).WillReturnError(context.DeadlineExceeded)
	if err := s.flushBlocklistHits(context.Background()); err == nil {
		t.Fatal("failed flush returned no error")
	}
	mock.ExpectExec("AddBlocklistHits").WithArgs(`{"`+blockedEntryID+`"}`, "{5}", sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	if err := s.flushBlocklistHits(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := s.flushBlocklistHits(context.Background()); err != nil {
		t.Fatalf("idle flush: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminListBlocklistEntriesShowsHits(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	ctx := context.WithValue(ctxAsOperator("op-user", testTenantID, "owner"), ctxkeys.KeyAuthType, "jwt")
	last := time.Unix(1_700_000_000, 0).UTC()
	mock.ExpectQuery("ListBlocklistEntries").WillReturnRows(sqlmock.NewRows(append(blocklistEntryColumns, "hit_count", "last_hit_at")).
		AddRow(blockedEntryID, "publisher_cidr", "198.51.100.0/24", "report", "op-user", last, nil, nil, "abuse", 42, last).
		AddRow(otherBlockedEntryID, "email", "a@example.com", "report", "op-user", last, nil, nil, "abuse", 0, nil))
	resp, err := s.AdminListBlocklistEntries(ctx, &commodorepb.AdminListBlocklistEntriesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	hit, quiet := resp.GetEntries()[0], resp.GetEntries()[1]
	if hit.GetHitCount() != 42 || !hit.GetLastHitAt().AsTime().Equal(last) || quiet.GetHitCount() != 0 || quiet.GetLastHitAt() != nil {
		t.Fatalf("entries = %v", resp.GetEntries())
	}
}

func TestBlocklistHitReportsNeedServiceCredentials(t *testing.T) {
	for _, method := range commodoreServiceOnlyMethods() {
		if method == commodorepb.InternalService_ReportBlocklistHits_FullMethodName {
			return
		}
	}
	t.Fatal("ReportBlocklistHits is not restricted to services")
}
