//go:build schema_verify

package grpc

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

func TestWalletChallengeRetention_RealPG(t *testing.T) {
	testWalletChallengeRetention(t, startCommodoreRealPG(t))
}

func TestWalletChallengeRetention_RealYugabyte(t *testing.T) {
	db, ok := dockerpg.OpenSharedYugabyteBaseline(t, "commodore_wallet_challenge_retention", "commodore")
	if !ok {
		t.Skip("requires the shared Yugabyte contract fixture")
	}
	testWalletChallengeRetention(t, db)
}

func testWalletChallengeRetention(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	now := time.Now().UTC()
	old, recent, future := now.Add(-48*time.Hour), now.Add(-time.Hour), now.Add(time.Hour)
	insert := func(expiry time.Time, consumed any) string {
		t.Helper()
		id := uuid.NewString()
		hash := sha256.Sum256([]byte(id))
		if _, err := db.ExecContext(ctx, `INSERT INTO commodore.wallet_auth_challenges
(id,wallet_address,chain_id,message_hash,expires_at,consumed_at) VALUES($1::uuid,'0x0000000000000000000000000000000000000001',1,$2,$3,$4)`,
			id, hash[:], expiry, consumed); err != nil {
			t.Fatal(err)
		}
		return id
	}
	keep := map[string]bool{
		insert(future, nil):    true,  // live
		insert(recent, nil):    true,  // expired inside the window
		insert(recent, recent): true,  // consumed inside the window
		insert(old, old):       false, // consumed past the window
	}
	for i := 0; i < int(walletChallengeRetentionBatch)+2; i++ {
		keep[insert(old, nil)] = false // expired past the window
	}
	s := &CommodoreServer{db: db, logger: logrus.New()}
	first, err := s.sweepWalletChallengeRetention(ctx)
	if err != nil || first != int64(walletChallengeRetentionBatch)+1 {
		t.Fatalf("bounded sweep deleted=%d want=%d err=%v", first, walletChallengeRetentionBatch+1, err)
	}
	second, err := s.sweepWalletChallengeRetention(ctx)
	if err != nil || second != 2 {
		t.Fatalf("remaining batch deleted=%d want=2 err=%v", second, err)
	}
	third, err := s.sweepWalletChallengeRetention(ctx)
	if err != nil || third != 0 {
		t.Fatalf("retention not idempotent: deleted=%d err=%v", third, err)
	}
	for id, want := range keep {
		var retained bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM commodore.wallet_auth_challenges WHERE id=$1)`, id).Scan(&retained); err != nil || retained != want {
			t.Fatalf("challenge %s retained=%t want=%t err=%v", id, retained, want, err)
		}
	}
}
