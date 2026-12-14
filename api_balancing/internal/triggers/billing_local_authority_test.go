package triggers

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/DATA-DOG/go-sqlmock"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// burstBillingStatus reads one tenant's billing status from callers media
// requests at once, the way a viewer burst does.
func burstBillingStatus(p *Processor, callers int, tenantID string) []*BillingStatus {
	start := make(chan struct{})
	results := make([]*BillingStatus, callers)
	var done sync.WaitGroup
	done.Add(callers)
	for i := range callers {
		go func() {
			defer done.Done()
			<-start
			ctx := control.MediaRequestContext(context.Background(), "mist_user_new")
			results[i] = p.GetBillingStatus(ctx, "stream-internal", tenantID)
		}()
	}
	close(start)
	done.Wait()
	return results
}

// A cell holding signed tenant authority answers billing from it. When the
// local read fails under load, a media request answers from what the cell
// already knows and never asks Quartermaster.
func TestBillingStatusWithLocalAuthorityNeverAsksQuartermasterWhenLocalReadFails(t *testing.T) {
	p, mock, closeDB, _, _ := localAuthorityFixture(t)
	defer closeDB()
	mock.MatchExpectationsInOrder(false)
	fake := &countingTenantAdmission{
		response: &quartermasterpb.ValidateTenantResponse{Valid: true, IsActive: true, BillingModel: "postpaid"},
	}
	p.tenantAdmission = fake
	const tenantID = "10000000-0000-0000-0000-000000000001"
	const callers = 50
	for range callers {
		mock.ExpectQuery("GetLocalTenantAuthority").WillReturnError(context.DeadlineExceeded)
	}

	statuses := burstBillingStatus(p, callers, tenantID)
	if got := fake.calls.Load(); got != 0 {
		t.Fatalf("Quartermaster ValidateTenant calls beneath media requests = %d, want 0", got)
	}
	for _, status := range statuses {
		if status == nil || status.State != BillingStatusUnavailable {
			t.Fatalf("status = %+v, want unavailable when neither the local read nor anything known answers", status)
		}
	}
}

func TestBillingStatusWithLocalAuthorityAnswersFromKnownStatusWhenLocalReadFails(t *testing.T) {
	p, mock, closeDB, _, _ := localAuthorityFixture(t)
	defer closeDB()
	mock.MatchExpectationsInOrder(false)
	fake := &countingTenantAdmission{
		response: &quartermasterpb.ValidateTenantResponse{Valid: true, IsActive: true, BillingModel: "postpaid"},
	}
	p.tenantAdmission = fake
	const tenantID = "10000000-0000-0000-0000-000000000001"
	p.billingCache.Set(tenantID, &BillingStatus{TenantID: tenantID, BillingModel: "prepaid", State: BillingStatusHealthy}, time.Minute)
	const callers = 50
	for range callers {
		mock.ExpectQuery("GetLocalTenantAuthority").WillReturnError(context.DeadlineExceeded)
	}

	for _, status := range burstBillingStatus(p, callers, tenantID) {
		if status == nil || status.State != BillingStatusHealthy || status.BillingModel != "prepaid" || !status.FromCache {
			t.Fatalf("status = %+v, want the known prepaid healthy status", status)
		}
	}
	if got := fake.calls.Load(); got != 0 {
		t.Fatalf("Quartermaster ValidateTenant calls beneath media requests = %d, want 0", got)
	}
}

// A tenant whose local authority is missing or not yet ready keeps the
// connected path: the decision cache filled from Quartermaster.
func TestBillingStatusWithLocalAuthorityKeepsConnectedPathForMissingOrUnreadyTenant(t *testing.T) {
	const tenantID = "10000000-0000-0000-0000-000000000001"
	for _, tc := range []struct {
		name   string
		expect func(mock sqlmock.Sqlmock, tenantBytes []byte)
	}{
		{"missing", func(mock sqlmock.Sqlmock, _ []byte) {
			mock.ExpectQuery("GetLocalTenantAuthority").WillReturnError(sql.ErrNoRows)
		}},
		{"not ready", func(mock sqlmock.Sqlmock, tenantBytes []byte) {
			expectLocalTenant(mock, tenantBytes, time.Now().Add(time.Hour), false)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, mock, closeDB, tenantBytes, _ := localAuthorityFixture(t)
			defer closeDB()
			fake := &countingTenantAdmission{
				response: &quartermasterpb.ValidateTenantResponse{Valid: true, IsActive: true, BillingModel: "prepaid"},
			}
			p.tenantAdmission = fake
			tc.expect(mock, tenantBytes)

			ctx := control.MediaRequestContext(context.Background(), "mist_user_new")
			status := p.GetBillingStatus(ctx, "stream-internal", tenantID)
			if got := fake.calls.Load(); got != 1 {
				t.Fatalf("Quartermaster ValidateTenant calls = %d, want the connected load once", got)
			}
			if status == nil || status.State != BillingStatusHealthy || status.BillingModel != "prepaid" {
				t.Fatalf("status = %+v, want the Quartermaster prepaid healthy decision", status)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
