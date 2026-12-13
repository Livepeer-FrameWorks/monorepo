//go:build schema_verify

package verification

import (
	"context"
	"database/sql"
	"fmt"
	"os/exec"
	"sync"
	"testing"
	"time"

	"frameworks/api_billing/internal/database/purserdb"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	_ "github.com/lib/pq"
)

func startVerificationRealPG(t *testing.T) *sql.DB {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	name := fmt.Sprintf("fw-verification-realpg-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _ = dockerpg.CLI("rm", "-fv", name) })
	image, err := dockerpg.PostgresImage()
	if err != nil {
		t.Fatalf("resolve PostgreSQL test image: %v", err)
	}
	if output, err := dockerpg.Run("run", "-d", "--name", name, "-P", "-e", "POSTGRES_PASSWORD=harness", image); err != nil {
		t.Fatalf("docker run: %v\n%s", err, output)
	}
	port, err := dockerpg.DiscoverPublishedHostPort(name, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("postgres", fmt.Sprintf("postgres://postgres:harness@127.0.0.1:%s/postgres?sslmode=disable", port))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := dockerpg.WaitReady(db, name); err != nil {
		t.Fatal(err)
	}
	schema, err := dbsql.Content.ReadFile("schema/purser.sql")
	if err != nil {
		t.Fatalf("read Purser schema: %v", err)
	}
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatalf("apply Purser schema: %v", err)
	}
	return db
}

// rendezvousChecker holds every card verification that reaches it until both
// attempts have, or until the wait runs out. An attempt reaches it only after
// the duplicate-card check passed, so two attempts meeting here both passed it.
type rendezvousChecker struct {
	mu      sync.Mutex
	arrived int
	met     chan struct{}
}

func (c *rendezvousChecker) CardRefusal(context.Context, purserdb.DBTX, string, string) (string, error) {
	c.mu.Lock()
	c.arrived++
	if c.arrived == 2 {
		close(c.met)
	}
	c.mu.Unlock()
	select {
	case <-c.met:
	case <-time.After(2 * time.Second):
	}
	return "", nil
}

// Two free tenants verifying the same card at the same moment: one is
// verified and the other gets the duplicate-card refusal.
func TestVerifyByCardConcurrentSameCard_RealPG(t *testing.T) {
	db := startVerificationRealPG(t)
	ctx := context.Background()
	svc := New(db, cardBlocklist{}, &rendezvousChecker{met: make(chan struct{})})
	tenants := []string{"20000000-0000-4000-8000-000000000001", "20000000-0000-4000-8000-000000000002"}

	outcomes := make([]Outcome, len(tenants))
	errs := make([]error, len(tenants))
	var wg sync.WaitGroup
	for i, tenantID := range tenants {
		wg.Add(1)
		go func() {
			defer wg.Done()
			outcomes[i], errs[i] = svc.VerifyByCard(ctx, tenantID, Card{Fingerprint: "fp_shared", Brand: "visa", Last4: "4242"})
		}()
	}
	wg.Wait()

	verified, refused := 0, 0
	for i := range tenants {
		if errs[i] != nil {
			t.Fatalf("tenant %s: %v", tenants[i], errs[i])
		}
		switch {
		case outcomes[i].Verified:
			verified++
		case outcomes[i].Refusal == RefusalDuplicateCard:
			refused++
		}
	}
	if verified != 1 || refused != 1 {
		t.Fatalf("outcomes = %+v, want one verified tenant and one duplicate-card refusal", outcomes)
	}
	var holders int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM purser.tenant_verifications WHERE card_fingerprint = 'fp_shared' AND status = 'verified'`).Scan(&holders); err != nil {
		t.Fatal(err)
	}
	if holders != 1 {
		t.Fatalf("verified holders of the card = %d, want 1", holders)
	}
}
