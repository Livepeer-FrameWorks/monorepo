package grpc

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/outbox"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// A finalize that finds the stream's ingest stop still being delivered rolls
// back with a deferral the outbox worker logs at debug, and the inline path
// logs at info; any other finalize failure stays a warning.
func TestStreamFinalizeWaitingOnIngestStopIsADeferral(t *testing.T) {
	const (
		streamID = "30000000-0000-4000-8000-0000000000d1"
		tenantID = "10000000-0000-4000-8000-0000000000d1"
	)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectBegin()
	mock.ExpectQuery("UPDATE commodore.stream_cleanup_outbox").WithArgs(streamID, "lease", tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow(tenantID))
	mock.ExpectQuery("FROM commodore.media_authority_refresh_obligations").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectRollback()

	server := &CommodoreServer{db: db, logger: logrus.New()}
	finalizeErr := server.finalizeStreamDeletion(context.Background(), streamID, tenantID, "lease")
	if !errors.Is(finalizeErr, outbox.ErrSettlementDeferred) {
		t.Fatalf("finalize error = %v, want a settlement deferral", finalizeErr)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		err  error
		want logrus.Level
	}{
		{finalizeErr, logrus.InfoLevel},
		{errors.New("settle stream cleanup outbox: connection refused"), logrus.WarnLevel},
	} {
		logger, logs := logtest.NewNullLogger()
		logStreamFinalizeFailure(logger.WithField("stream_id", streamID), tc.err)
		if entry := logs.LastEntry(); entry == nil || entry.Level != tc.want {
			t.Fatalf("%v logged %+v, want %s", tc.err, entry, tc.want)
		}
	}
}
