//go:build schema_verify

package foghorndb

import (
	"database/sql"
	"errors"
	"testing"
)

func TestRecordingSource_RealPG(t *testing.T) {
	verifyRecordingSource(t, startFoghornCatalogPostgres(t))
}

func TestRecordingSource_RealYugabyte(t *testing.T) {
	verifyRecordingSource(t, startFoghornCatalogYugabyte(t))
}

// Only an active recording that this cell owns has a source.
func verifyRecordingSource(t *testing.T, db *sql.DB) {
	const (
		tenant   = "00000000-0000-0000-0000-00000000000c"
		dispatch = `{"node_id":"writer","source_node_id":"origin","source_runtime_name":"live+new","previous_source_runtime_name":"live+old"}`
	)
	q := New(db)
	for _, test := range []struct {
		hash, kind, status, dispatch string
		federated, found             bool
	}{
		{"recsource0000000000000000000001", "dvr", "requested", dispatch, false, true},
		{"recsource0000000000000000000002", "dvr", "starting", dispatch, false, true},
		{"recsource0000000000000000000003", "dvr", "recording", dispatch, false, true},
		{"recsource0000000000000000000004", "dvr", "recording", "{}", false, true},
		{"recsource0000000000000000000005", "dvr", "completed", dispatch, false, false},
		{"recsource0000000000000000000006", "dvr", "recording", dispatch, true, false},
		{"recsource0000000000000000000007", "clip", "recording", dispatch, false, false},
	} {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO foghorn.artifacts
			(artifact_hash, artifact_type, tenant_id, status, federated_pointer, dvr_start_dispatch)
			VALUES ($1, $2, $3, $4, $5, $6::jsonb)`, test.hash, test.kind, tenant, test.status, test.federated, test.dispatch); err != nil {
			t.Fatalf("%s: %v", test.hash, err)
		}
		row, err := q.GetRecordingSource(t.Context(), test.hash)
		if !test.found {
			if !errors.Is(err, sql.ErrNoRows) {
				t.Errorf("%s: %+v, %v, want no row", test.hash, row, err)
			}
			continue
		}
		want := GetRecordingSourceRow{TenantID: tenant}
		if test.dispatch == dispatch {
			want.NodeID, want.SourceNodeID = "writer", "origin"
			want.SourceRuntimeName, want.PreviousSourceRuntimeName = "live+new", "live+old"
		}
		if err != nil || row != want {
			t.Errorf("%s: %+v, %v, want %+v", test.hash, row, err, want)
		}
	}
}
