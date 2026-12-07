package grpc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"frameworks/api_billing/internal/handlers"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const automaticTopupReadTenant = "7b6f2d2e-3c1a-4f55-9f0e-8a1d2b3c4d5e"

func newAutomaticTopupReadServer(t *testing.T) (*PurserServer, sqlmock.Sqlmock, *logtest.Hook) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	logger, hook := logtest.NewNullLogger()
	logger.SetLevel(logrus.DebugLevel)
	return &PurserServer{db: db, logger: logger, billing: handlers.NewService(db, logger, nil, nil, nil, nil, nil)}, mock, hook
}

func TestGetAutomaticTopupNoRowsNeverMapsToUnavailable(t *testing.T) {
	server, mock, _ := newAutomaticTopupReadServer(t)
	mock.ExpectQuery("GetAutomaticTopupContext").WillReturnRows(sqlmock.NewRows([]string{"context"}))
	mock.ExpectQuery("GetAutomaticTopupSettings").WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}))

	out, err := server.GetAutomaticTopup(context.Background(), &purserpb.GetAutomaticTopupRequest{TenantId: automaticTopupReadTenant})
	if err != nil {
		t.Fatalf("a tenant without a billing subscription answered %v (code %s), want settings that report unavailable", err, status.Code(err))
	}
	if out.GetAvailable() || out.GetEnabled() {
		t.Fatalf("available=%t enabled=%t for a tenant without a billing subscription", out.GetAvailable(), out.GetEnabled())
	}
	if !strings.Contains(out.GetUnavailableReason(), "no billing subscription") {
		t.Fatalf("unavailable reason %q does not name the missing billing subscription", out.GetUnavailableReason())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestGetAutomaticTopupLogsTheCauseOfARealFailure(t *testing.T) {
	server, mock, hook := newAutomaticTopupReadServer(t)
	mock.ExpectQuery("GetAutomaticTopupContext").WillReturnError(errors.New("dial tcp 10.0.0.9:5433: connect: connection refused"))

	_, err := server.GetAutomaticTopup(context.Background(), &purserpb.GetAutomaticTopupRequest{TenantId: automaticTopupReadTenant})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("database failure answered %v, want Unavailable", err)
	}
	var logged bool
	for _, entry := range hook.AllEntries() {
		cause, _ := entry.Data[logrus.ErrorKey].(error)
		if cause != nil && strings.Contains(cause.Error(), "connection refused") && entry.Data["tenant_id"] == automaticTopupReadTenant {
			logged = true
		}
	}
	if !logged {
		t.Fatalf("the cause of the failed read was not logged with the tenant; entries: %d", len(hook.AllEntries()))
	}
}
