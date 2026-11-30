//go:build schema_verify

package grpc

import (
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
)

// Every reason Foghorn can deliver must fit the restream target's row. A reason the table refuses keeps
// its status update failing on every retry.
func TestEveryPushTargetReasonIsStored_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	tenant, stream, target := uuid.NewString(), uuid.NewString(), uuid.NewString()
	// Only the reason's constraint matters here, so the target needs no stream row.
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, statement := range []string{
		`SET session_replication_role = replica`,
		`INSERT INTO commodore.push_targets (id, tenant_id, stream_id, name, target_uri) VALUES ('` + target + `', '` + tenant + `', '` + stream + `', 'target', 'encrypted')`,
	} {
		if _, err := conn.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	for number, name := range commodorepb.PushTargetStatusReason_name {
		t.Run(name, func(t *testing.T) {
			code := pushTargetStatusReasonCode(commodorepb.PushTargetStatusReason(number))
			if number != 0 && code == "unspecified" && name != "PUSH_TARGET_STATUS_REASON_NONE" {
				t.Errorf("%s has no reason code", name)
			}
			result, err := conn.ExecContext(t.Context(), `UPDATE commodore.push_targets SET reason_code = $1 WHERE id = $2 AND tenant_id = $3`, code, target, tenant)
			if err != nil {
				t.Fatalf("store %q: %v", code, err)
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("stored %d rows, %v", n, err)
			}
		})
	}
}
