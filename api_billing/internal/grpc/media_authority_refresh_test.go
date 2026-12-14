package grpc

import (
	"context"
	"errors"
	"frameworks/api_billing/internal/handlers"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	"github.com/DATA-DOG/go-sqlmock"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
)

type failingRefreshTierReconciler struct{}

func (failingRefreshTierReconciler) OfficialClusterIDs(context.Context) (map[string]bool, error) {
	return nil, nil
}

func (failingRefreshTierReconciler) Reconcile(context.Context, string, int32, string) ([]string, string, error) {
	return nil, "", errors.New("quartermaster unavailable")
}

func (failingRefreshTierReconciler) RevokeDNSEntitlements(context.Context, string) error {
	return nil
}

type recordingRefreshClient struct{ calls int }

func (c *recordingRefreshClient) RequestMediaAuthorityRefresh(context.Context, string, string, string, string) (*commodorepb.RequestMediaAuthorityRefreshResponse, error) {
	c.calls++
	return &commodorepb.RequestMediaAuthorityRefreshResponse{Accepted: true}, nil
}

type blockingPurserRefreshClient struct {
	arrived chan<- struct{}
	release <-chan struct{}
}

func (c blockingPurserRefreshClient) RequestMediaAuthorityRefresh(context.Context, string, string, string, string) (*commodorepb.RequestMediaAuthorityRefreshResponse, error) {
	c.arrived <- struct{}{}
	<-c.release
	return &commodorepb.RequestMediaAuthorityRefreshResponse{Accepted: true}, nil
}

func TestPurserMediaAuthorityRefreshBatchDeliversConcurrently(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	id1 := "10000000-0000-0000-0000-000000000001"
	id2 := "10000000-0000-0000-0000-000000000002"
	mock.ExpectQuery(`(?s)WITH candidates AS.*UPDATE purser\.media_authority_refresh_outbox`).
		WithArgs(mediaAuthorityRefreshLease.Milliseconds(), mediaAuthorityRefreshBatchSize).
		WillReturnRows(sqlmock.NewRows([]string{"id", "source_event_id", "tenant_id", "reason", "attempts", "revision"}).
			AddRow(id1, "event-1", "tenant-1", "billing_changed", 1, 1).
			AddRow(id2, "event-2", "tenant-2", "billing_changed", 1, 1))
	mock.ExpectExec(`UPDATE purser\.media_authority_refresh_outbox`).WithArgs(uuid.MustParse(id1), int64(1)).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`UPDATE purser\.media_authority_refresh_outbox`).WithArgs(uuid.MustParse(id2), int64(1)).WillReturnResult(sqlmock.NewResult(0, 1))

	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, _, batchErr := (&PurserServer{db: db}).deliverMediaAuthorityRefreshBatch(context.Background(), blockingPurserRefreshClient{arrived: arrived, release: release})
		done <- batchErr
	}()
	for range 2 {
		select {
		case <-arrived:
		case <-time.After(time.Second):
			t.Fatal("refresh rows were not delivered concurrently")
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPurserMediaAuthorityRefreshRetainsRowWhenEntitlementReconcileFails(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := uuid.MustParse("10000000-0000-0000-0000-000000000003")
	mock.ExpectQuery(`SELECT ts\.tier_id::text AS tier_id, COALESCE\(bt\.tier_level, 0\)::integer AS tier_level, bt\.tier_name`).
		WithArgs("tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"tier_id", "tier_level", "tier_name"}).AddRow("tier-paid", int32(2), "supporter"))
	mock.ExpectExec(`UPDATE purser\.media_authority_refresh_outbox`).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), id, int64(4)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	client := &recordingRefreshClient{}
	s := &PurserServer{db: db, tierReconciler: failingRefreshTierReconciler{}}
	delivered, err := s.deliverMediaAuthorityRefreshRow(context.Background(), client, purserdb.ClaimMediaAuthorityRefreshBatchRow{
		ID: id.String(), TenantID: "tenant-1", SourceEventID: "event-3", Reason: "subscription_authority_changed", Attempts: 2, Revision: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if delivered {
		t.Fatal("a rescheduled refresh must not report delivery")
	}
	if client.calls != 0 {
		t.Fatalf("Commodore refresh calls = %d, want 0 before entitlement convergence", client.calls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestUsageRefreshDoesNotDependOnQuartermasterEntitlementReconcile(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := uuid.MustParse("10000000-0000-0000-0000-000000000004")
	mock.ExpectExec(`UPDATE purser\.media_authority_refresh_outbox`).
		WithArgs(id, int64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	client := &recordingRefreshClient{}
	s := &PurserServer{db: db, tierReconciler: failingRefreshTierReconciler{}}
	if delivered, err := s.deliverMediaAuthorityRefreshRow(context.Background(), client, purserdb.ClaimMediaAuthorityRefreshBatchRow{
		ID: id.String(), TenantID: "tenant-1", SourceEventID: "event-4", Reason: "allowance_usage_changed", Attempts: 1, Revision: 1,
	}); err != nil || !delivered {
		t.Fatalf("delivered=%v err=%v, want a delivered refresh", delivered, err)
	}
	if client.calls != 1 {
		t.Fatalf("Commodore refresh calls = %d, want 1 without Quartermaster dependency", client.calls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMediaAuthorityRefreshReleasesSupersededCompletionFence(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := uuid.MustParse("10000000-0000-0000-0000-000000000005")
	mock.ExpectExec(`UPDATE purser\.media_authority_refresh_outbox`).WithArgs(id, int64(2)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`UPDATE purser\.media_authority_refresh_outbox`).WithArgs(id, int64(2)).WillReturnResult(sqlmock.NewResult(0, 1))
	client := &recordingRefreshClient{}
	if delivered, err := (&PurserServer{db: db}).deliverMediaAuthorityRefreshRow(context.Background(), client, purserdb.ClaimMediaAuthorityRefreshBatchRow{
		ID: id.String(), TenantID: "tenant-1", SourceEventID: "event-5", Reason: "allowance_usage_changed", Attempts: 1, Revision: 2,
	}); err != nil || delivered {
		t.Fatalf("delivered=%v err=%v, want a superseded refresh released without error", delivered, err)
	}
	if client.calls != 1 {
		t.Fatalf("Commodore refresh calls = %d, want 1", client.calls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMediaAuthorityRefreshEntitlementDependencyReasons(t *testing.T) {
	for _, reason := range []string{"subscription_authority_changed", "subscription_entitlement_changed", "tier_entitlement_changed", "billing_tier_authority_changed"} {
		if !mediaAuthorityRefreshRequiresEntitlementReconcile(reason) {
			t.Fatalf("%q must reconcile entitlements", reason)
		}
	}
	for _, reason := range []string{"allowance_usage_changed", "prepaid_admission_gate_changed", "tier_allowance_changed"} {
		if mediaAuthorityRefreshRequiresEntitlementReconcile(reason) {
			t.Fatalf("%q must not depend on entitlement reconciliation", reason)
		}
	}
}

type countingRefreshClient struct{ calls atomic.Int64 }

func (c *countingRefreshClient) RequestMediaAuthorityRefresh(context.Context, string, string, string, string) (*commodorepb.RequestMediaAuthorityRefreshResponse, error) {
	c.calls.Add(1)
	return &commodorepb.RequestMediaAuthorityRefreshResponse{Accepted: true}, nil
}

// A fully delivered full batch means more rows may be due: one drain claims again instead of waiting a poll.
func TestPurserMediaAuthorityRefreshDrainsPastFullDeliveredBatch(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	cols := []string{"id", "source_event_id", "tenant_id", "reason", "attempts", "revision"}
	claim := `(?s)WITH candidates AS.*UPDATE purser\.media_authority_refresh_outbox`
	rows := sqlmock.NewRows(cols)
	for range int(mediaAuthorityRefreshBatchSize) {
		id := uuid.New()
		rows.AddRow(id.String(), "event", "tenant-1", "billing_changed", 1, 1)
		mock.ExpectExec(`UPDATE purser\.media_authority_refresh_outbox`).WithArgs(id, int64(1)).WillReturnResult(sqlmock.NewResult(0, 1))
	}
	mock.ExpectQuery(claim).WithArgs(mediaAuthorityRefreshLease.Milliseconds(), mediaAuthorityRefreshBatchSize).WillReturnRows(rows)
	mock.ExpectQuery(claim).WithArgs(mediaAuthorityRefreshLease.Milliseconds(), mediaAuthorityRefreshBatchSize).WillReturnRows(sqlmock.NewRows(cols))

	client := &countingRefreshClient{}
	if err := (&PurserServer{db: db}).drainMediaAuthorityRefreshOutbox(context.Background(), client); err != nil {
		t.Fatal(err)
	}
	if got := client.calls.Load(); got != int64(mediaAuthorityRefreshBatchSize) {
		t.Fatalf("delivered %d, want %d", got, mediaAuthorityRefreshBatchSize)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

type retryingGrantCache struct {
	handlers.CommodoreClient
	err   error
	calls int
}

func (c *retryingGrantCache) InvalidateTenantCache(context.Context, string, string) (*foghorncontrolpb.InvalidateTenantCacheResponse, error) {
	c.calls++
	return &foghorncontrolpb.InvalidateTenantCacheResponse{}, c.err
}

func TestSubscriptionRefreshProgressesAndRetriesCacheFailure(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := uuid.New()
	row := purserdb.ClaimMediaAuthorityRefreshBatchRow{ID: id.String(), TenantID: "tenant", SourceEventID: "grant-commit", Reason: "subscription_authority_changed", Attempts: 1, Revision: 4}
	cache := &retryingGrantCache{err: errors.New("Commodore unavailable")}
	refresh := &recordingRefreshClient{}
	server := &PurserServer{db: db, commodoreClient: cache}
	mock.ExpectExec(`UPDATE purser\.media_authority_refresh_outbox`).WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), id, int64(4)).WillReturnResult(sqlmock.NewResult(0, 1))
	delivered, err := server.deliverMediaAuthorityRefreshRow(context.Background(), refresh, row)
	if err != nil || delivered || refresh.calls != 1 || cache.calls != 1 {
		t.Fatalf("delivery=%v err=%v refresh=%d cache=%d", delivered, err, refresh.calls, cache.calls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

type failingRefreshCache struct{ recordingCommodoreCache }

func (*failingRefreshCache) InvalidateTenantCache(ctx context.Context, _, _ string) (*foghorncontrolpb.InvalidateTenantCacheResponse, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, errors.New("recipient unavailable")
}

func TestPurserRefreshRetainsFailedCacheObligationAfterAuthorityAcceptance(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := uuid.MustParse("10000000-0000-0000-0000-000000000011")
	mock.ExpectExec(`UPDATE purser\.media_authority_refresh_outbox`).WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), id, int64(7)).WillReturnResult(sqlmock.NewResult(0, 1))
	client := &recordingRefreshClient{}
	s := &PurserServer{db: db, commodoreClient: &failingRefreshCache{}}
	delivered, err := s.deliverMediaAuthorityRefreshRow(context.Background(), client, purserdb.ClaimMediaAuthorityRefreshBatchRow{
		ID: id.String(), TenantID: "tenant-1", SourceEventID: "same-event", Reason: "subscription_authority_changed", Attempts: 1, Revision: 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	if delivered {
		t.Fatal("cache failure disappeared behind accepted authority refresh")
	}
	if client.calls != 1 {
		t.Fatalf("authority work blocked by cache failure: calls=%d", client.calls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Every verification change queues a tenant_verification_changed refresh in
// its own transaction: card, payment, top-up and paid-tier triggers, operator
// changes and the classification. Delivering it drops Commodore's and, through
// Commodore's fan-out, every Foghorn's cached billing decision for the tenant,
// so a newly verified tenant is not refused from a cached unverified answer.
func TestVerificationRefreshInvalidatesTenantCaches(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := uuid.New()
	mock.ExpectExec(`UPDATE purser\.media_authority_refresh_outbox`).WithArgs(id, int64(2)).WillReturnResult(sqlmock.NewResult(0, 1))
	cache := &recordingCommodoreCache{}
	refresh := &recordingRefreshClient{}
	server := &PurserServer{db: db, commodoreClient: cache}
	delivered, err := server.deliverMediaAuthorityRefreshRow(context.Background(), refresh, purserdb.ClaimMediaAuthorityRefreshBatchRow{
		ID: id.String(), TenantID: "tenant-v", SourceEventID: "verification", Reason: "tenant_verification_changed", Attempts: 1, Revision: 2,
	})
	if err != nil || !delivered || refresh.calls != 1 {
		t.Fatalf("delivered=%v err=%v refresh=%d", delivered, err, refresh.calls)
	}
	if cache.tenantID != "tenant-v" || cache.reason != "tenant_verification_changed" {
		t.Fatalf("tenant cache invalidation = %q/%q, want tenant-v/tenant_verification_changed", cache.tenantID, cache.reason)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A verification refresh whose cache invalidation fails stays queued and is
// retried, so the caches are dropped once Commodore answers.
func TestVerificationRefreshRetriesFailedCacheInvalidation(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := uuid.New()
	mock.ExpectExec(`UPDATE purser\.media_authority_refresh_outbox`).WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), id, int64(3)).WillReturnResult(sqlmock.NewResult(0, 1))
	server := &PurserServer{db: db, commodoreClient: &failingRefreshCache{}}
	delivered, err := server.deliverMediaAuthorityRefreshRow(context.Background(), &recordingRefreshClient{}, purserdb.ClaimMediaAuthorityRefreshBatchRow{
		ID: id.String(), TenantID: "tenant-v", SourceEventID: "verification", Reason: "tenant_verification_changed", Attempts: 1, Revision: 3,
	})
	if err != nil || delivered {
		t.Fatalf("delivered=%v err=%v, want the row rescheduled", delivered, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
