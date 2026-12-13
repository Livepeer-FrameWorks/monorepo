package control

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
)

const testPublisherAddress = "203.0.113.7"

// A minted generation stores the publisher address PUSH_REWRITE reported.
func TestMintIngestSessionRecordsPublisherAddress(t *testing.T) {
	conn, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	prev := GetDB()
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev); _ = conn.Close() })

	mock.ExpectBegin()
	mock.ExpectExec(`pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`ingest_admission_abandonments`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectExec(`pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`start_trigger_uuid = \$3\s+FOR UPDATE`).WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`stream_internal_name = \$2 AND ended_at IS NULL`).WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`ingest_close_tombstones`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	args := make([]driver.Value, 0, 10)
	for range 9 {
		args = append(args, sqlmock.AnyArg())
	}
	args = append(args, testPublisherAddress)
	mock.ExpectQuery(`INSERT INTO foghorn.ingest_sessions[\s\S]*publisher_address`).WithArgs(args...).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uuid.NewString()))
	mock.ExpectCommit()

	_, outcome, err := MintIngestSession(t.Context(), IngestSessionRequest{
		TenantID: uuid.NewString(), NodeID: "edge-1", InternalName: "stream", ConnectorPID: 42,
		TriggerUUID: "execution", StartedAtMillis: time.Now().UnixMilli(), PublisherAddress: " " + testPublisherAddress + " ",
	}, logging.NewLogger())
	if err != nil || outcome != IngestSessionActive {
		t.Fatalf("mint = %v, %v", outcome, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The stored-procedure admission path passes the address to the SQL function,
// which writes it on the new generation.
func TestPublisherPrepareCarriesPublisherAddress(t *testing.T) {
	conn, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	generation := uuid.NewString()
	response := `{"outcome":1,"generation":"` + generation + `","source_revision":1,"runtime_name":"live+stream"}`
	mock.ExpectQuery("SELECT foghorn.prepare_publisher_admission_v1").WithArgs(publisherAddressMatcher{want: testPublisherAddress}).
		WillReturnRows(sqlmock.NewRows([]string{"result"}).AddRow([]byte(response)))
	req := IngestSessionRequest{TenantID: uuid.NewString(), StreamID: uuid.NewString(), NodeID: "publisher", InternalName: "stream",
		ConnectorPID: 1, TriggerUUID: "execution", StartedAtMillis: time.Now().UnixMilli(), PublisherAddress: testPublisherAddress}
	got, err := NewPublisherAdmissionRepository(conn).Prepare(t.Context(), req, logging.NewLogger())
	if err != nil || got.Generation != generation {
		t.Fatalf("prepare = %+v, %v", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An oversized value is not an IP literal; it is dropped rather than truncated
// into a misleading address.
func TestIngestPublisherAddressBounds(t *testing.T) {
	if got := ingestPublisherAddress(" 2001:db8::1 "); got != "2001:db8::1" {
		t.Fatalf("address = %q", got)
	}
	long := make([]byte, 65)
	for i := range long {
		long[i] = 'a'
	}
	if got := ingestPublisherAddress(string(long)); got != "" {
		t.Fatalf("oversized address = %q", got)
	}
}

type publisherAddressMatcher struct{ want string }

func (m publisherAddressMatcher) Match(value driver.Value) bool {
	data, ok := value.([]byte)
	if !ok {
		return false
	}
	var payload struct {
		PublisherAddress string `json:"publisher_address"`
	}
	return json.Unmarshal(data, &payload) == nil && payload.PublisherAddress == m.want
}
