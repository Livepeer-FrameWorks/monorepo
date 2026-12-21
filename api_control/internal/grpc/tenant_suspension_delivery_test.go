package grpc

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// suspensionReceiverFake applies Quartermaster's revision rule.
type suspensionReceiverFake struct {
	err       error
	suspended bool
	revision  int64
	calls     int
}

func (f *suspensionReceiverFake) SetTenantOperatorSuspension(_ context.Context, req *quartermasterpb.SetTenantOperatorSuspensionRequest) (*quartermasterpb.SetTenantOperatorSuspensionResponse, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	applied := req.GetRevision() > f.revision
	if applied {
		f.suspended, f.revision = req.GetSuspended(), req.GetRevision()
	}
	return &quartermasterpb.SetTenantOperatorSuspensionResponse{Suspended: f.suspended, Revision: f.revision, Applied: applied}, nil
}

func TestDeliverTenantSuspensionNow(t *testing.T) {
	const confirm, advance, failure = "ConfirmTenantSuspension", "AdvanceTenantSuspensionRevision", "RecordTenantSuspensionFailure"
	for _, test := range []struct {
		name               string
		receiver           suspensionReceiverFake
		suspended, pending bool
		revision           int64
		writes             []string
		rows               int64
		calls              int
		confirmed          bool
	}{
		{name: "confirmed", suspended: true, pending: true, revision: 2, writes: []string{confirm}, rows: 1, calls: 1, confirmed: true},
		{name: "suspension from before deliveries existed", suspended: true, pending: true, revision: 1, writes: []string{confirm}, rows: 1, calls: 1, confirmed: true},
		{name: "already confirmed", suspended: true, revision: 2, confirmed: true},
		{name: "Quartermaster unavailable", receiver: suspensionReceiverFake{err: status.Error(codes.Unavailable, "down")}, suspended: true, pending: true, revision: 2, writes: []string{failure}, calls: 1},
		{name: "Quartermaster without the call", receiver: suspensionReceiverFake{err: status.Error(codes.Unimplemented, "unknown")}, suspended: true, pending: true, revision: 2, writes: []string{failure}, calls: 1},
		{name: "tenant unknown to Quartermaster", receiver: suspensionReceiverFake{err: status.Error(codes.NotFound, "tenant")}, suspended: true, pending: true, revision: 2, writes: []string{confirm}, rows: 1, calls: 1, confirmed: true},
		{name: "changed again meanwhile", suspended: true, pending: true, revision: 2, writes: []string{confirm}, calls: 1},
		{name: "Quartermaster holds the other state under a later number", receiver: suspensionReceiverFake{suspended: true, revision: 7}, pending: true, revision: 3, writes: []string{advance, failure}, calls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectQuery("GetTenantSuspensionDelivery").WithArgs(suspensionTestTenant).
				WillReturnRows(sqlmock.NewRows([]string{"suspended", "revision", "pending"}).AddRow(test.suspended, test.revision, test.pending))
			for _, write := range test.writes {
				expected := mock.ExpectExec(write)
				if write == advance {
					expected.WithArgs(int64(8), suspensionTestTenant, test.revision)
				}
				expected.WillReturnResult(sqlmock.NewResult(0, test.rows))
			}
			server := &CommodoreServer{db: db, logger: logrus.New(), suspensionReceiver: &test.receiver}
			if got := server.deliverTenantSuspensionNow(context.Background(), suspensionTestTenant); got != test.confirmed || test.receiver.calls != test.calls {
				t.Errorf("confirmed = %v after %d calls, want %v after %d", got, test.receiver.calls, test.confirmed, test.calls)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

// A failed delivery does not keep the worker from the next tenant's.
func TestRetryTenantSuspensionsContinuesAfterFailure(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	columns := []string{"tenant_id", "suspended", "suspension_revision"}
	for range 2 {
		mock.ExpectQuery("ClaimPendingTenantSuspensions").WillReturnRows(sqlmock.NewRows(columns).AddRow(suspensionTestTenant, true, 2))
		mock.ExpectExec("RecordTenantSuspensionFailure").WillReturnResult(sqlmock.NewResult(0, 1))
	}
	mock.ExpectQuery("ClaimPendingTenantSuspensions").WillReturnRows(sqlmock.NewRows(columns))
	receiver := &suspensionReceiverFake{err: status.Error(codes.Unavailable, "down")}
	(&CommodoreServer{db: db, logger: logrus.New(), suspensionReceiver: receiver}).retryTenantSuspensionsOnce(context.Background())
	if receiver.calls != 2 {
		t.Errorf("calls = %d, want 2", receiver.calls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}
