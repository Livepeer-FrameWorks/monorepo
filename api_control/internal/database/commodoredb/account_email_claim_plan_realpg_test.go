//go:build schema_verify

package commodoredb

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Every mail is claimed on its own, so a claim that reads all mail that is due
// makes a backlog cost its square.
func TestAccountEmailClaimReadsOnlyTheMailItTakes_RealPG(t *testing.T) {
	db := startCommodoreQueryCatalogRealPG(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	tenant := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO commodore.account_email_outbox(user_id,tenant_id,purpose,attempts,next_attempt_at)
		SELECT gen_random_uuid(),$1,'verification',i%4,NOW()-i*INTERVAL '1 second' FROM generate_series(1,5000) i`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO commodore.account_email_outbox(user_id,tenant_id,purpose,status,attempts,next_attempt_at,payload)
		VALUES(gen_random_uuid(),$1,'password_reset','security_pending',2,NOW()-INTERVAL '1 second','{}')`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `ANALYZE commodore.account_email_outbox`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var raw []byte
	if err = tx.QueryRowContext(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+claimAccountEmailBatch).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plans []struct{ Plan capCandidatePlanNode }
	if err = json.Unmarshal(raw, &plans); err != nil {
		t.Fatal(err)
	}
	var read float64
	var inspect func(capCandidatePlanNode)
	inspect = func(node capCandidatePlanNode) {
		if strings.Contains(node.Type, "Scan") {
			read += (node.Rows + node.Filtered + node.Rechecked) * node.Loops
		}
		for _, child := range node.Plans {
			inspect(child)
		}
	}
	for _, plan := range plans {
		inspect(plan.Plan)
	}
	if read > 2 {
		t.Fatalf("claiming one mail read %.0f of the 5001 that are due: %s", read, raw)
	}
	var purpose string
	if err = tx.QueryRowContext(ctx, "SELECT purpose FROM ("+claimAccountEmailBatch+") claimed").Scan(&purpose); err != nil || purpose != "password_reset" {
		t.Fatalf("claimed %q %v, want the password reset", purpose, err)
	}
}
