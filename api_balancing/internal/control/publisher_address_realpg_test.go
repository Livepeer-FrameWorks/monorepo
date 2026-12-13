//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
)

// Both admission paths persist the publisher address on the generation they
// mint: prepare_publisher_admission_v1 and the direct InsertIngestSession.
func TestIngestSessionPersistsPublisherAddress_RealPG(t *testing.T) {
	useRealPG(t)
	ctx := context.Background()
	readAddress := func(t *testing.T, generation string) sql.NullString {
		t.Helper()
		var address sql.NullString
		if err := db.QueryRowContext(ctx, `SELECT publisher_address FROM foghorn.ingest_sessions WHERE id = $1::uuid`, generation).Scan(&address); err != nil {
			t.Fatalf("read publisher address: %v", err)
		}
		return address
	}

	t.Run("prepare_publisher_admission_v1", func(t *testing.T) {
		req := publisherEndRequest("node-" + uuid.NewString())
		req.PublisherAddress = "198.51.100.23"
		prepared, err := NewPublisherAdmissionRepository(db).Prepare(ctx, req, logging.NewLogger())
		if err != nil || prepared.Outcome != IngestSessionActive {
			t.Fatalf("prepare: %+v %v", prepared, err)
		}
		if got := readAddress(t, prepared.Generation); !got.Valid || got.String != "198.51.100.23" {
			t.Fatalf("publisher_address = %+v", got)
		}
	})
	t.Run("InsertIngestSession", func(t *testing.T) {
		req := publisherEndRequest("node-" + uuid.NewString())
		req.StreamID = ""
		req.PublisherAddress = "2001:db8::23"
		generation, outcome, err := MintIngestSession(ctx, req, logging.NewLogger())
		if err != nil || outcome != IngestSessionActive {
			t.Fatalf("mint: %v %v", outcome, err)
		}
		if got := readAddress(t, generation); !got.Valid || got.String != "2001:db8::23" {
			t.Fatalf("publisher_address = %+v", got)
		}
	})
	t.Run("no address stores NULL", func(t *testing.T) {
		req := publisherEndRequest("node-" + uuid.NewString())
		prepared, err := NewPublisherAdmissionRepository(db).Prepare(ctx, req, logging.NewLogger())
		if err != nil || prepared.Outcome != IngestSessionActive {
			t.Fatalf("prepare: %+v %v", prepared, err)
		}
		if got := readAddress(t, prepared.Generation); got.Valid {
			t.Fatalf("publisher_address = %+v, want NULL", got)
		}
	})
}
