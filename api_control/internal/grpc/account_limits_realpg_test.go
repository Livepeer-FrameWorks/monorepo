//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	fieldcrypt "github.com/Livepeer-FrameWorks/monorepo/pkg/crypto"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/resourcelimits"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

type accountLimitFixture struct {
	db             *sql.DB
	replicas       []*CommodoreServer
	tenant, userID string
}

func newAccountLimitFixture(t *testing.T, db *sql.DB) *accountLimitFixture {
	t.Helper()
	f := &accountLimitFixture{db: db, tenant: uuid.NewString(), userID: uuid.NewString()}
	keys, err := fieldcrypt.NewFieldKeyring("active", []byte("active-field-key-material-32-bytes"), nil, nil, "push-target-uri")
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		f.replicas = append(f.replicas, &CommodoreServer{db: db, logger: logrus.New(), tokenHasher: testTokenHasher(t), fieldEncryptor: keys, streamAdmissionBilling: trustBilling{}})
	}
	f.exec(t, `INSERT INTO commodore.users (id, tenant_id, email, role) VALUES ($1::uuid, $2::uuid, $3, 'owner')`, f.userID, f.tenant, f.userID+"@example.com")
	return f
}

func (f *accountLimitFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// addStreams stores n streams and returns the first one's ID.
func (f *accountLimitFixture) addStreams(t *testing.T, n int) string {
	t.Helper()
	first := uuid.NewString()
	for i := range n {
		id := first
		if i > 0 {
			id = uuid.NewString()
		}
		f.exec(t, `INSERT INTO commodore.streams (id, tenant_id, user_id, stream_key, playback_id, internal_name, title)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, 'stored')`, id, f.tenant, f.userID, "sk-"+id, "pb-"+id[:12], "in-"+id)
	}
	return first
}

func (f *accountLimitFixture) addTargets(t *testing.T, streamID string, n int, enabled bool) {
	t.Helper()
	f.exec(t, `INSERT INTO commodore.push_targets (tenant_id, stream_id, platform, name, target_uri, is_enabled)
		SELECT $1::uuid, $2::uuid, 'custom', 'stored', 'stored-' || n, $4 FROM generate_series(1, $3::int) n`, f.tenant, streamID, n, enabled)
}

// race runs attempts concurrently over the replicas and returns the errors of
// those that failed.
func (f *accountLimitFixture) race(attempts int, call func(s *CommodoreServer, i int) error) []error {
	var (
		wait     sync.WaitGroup
		mu       sync.Mutex
		failures []error
	)
	start := make(chan struct{})
	for i := range attempts {
		wait.Go(func() {
			<-start
			if err := call(f.replicas[i%len(f.replicas)], i); err != nil {
				mu.Lock()
				failures = append(failures, err)
				mu.Unlock()
			}
		})
	}
	close(start)
	wait.Wait()
	return failures
}

func wantOnlyLimitFailures(t *testing.T, failures []error, want int, resource grpcutil.LimitedResource) {
	t.Helper()
	for _, err := range failures {
		if _, got, _, ok := grpcutil.ResourceLimitState(err); !ok || got != resource {
			t.Errorf("concurrent addition failed with %v, want the %s limit", err, resource)
		}
	}
	if len(failures) != want {
		t.Errorf("%d concurrent additions refused, want %d", len(failures), want)
	}
}

func TestAccountLimits_RealPG(t *testing.T) {
	testAccountLimits(t, startCommodoreRealPG(t))
}

func TestAccountLimits_RealYugabyte(t *testing.T) {
	db, ok := dockerpg.OpenSharedYugabyteBaseline(t, "commodore_account_limits", "commodore")
	if !ok {
		return
	}
	testAccountLimits(t, db)
}

func testAccountLimits(t *testing.T, db *sql.DB) {
	const attempts = 12
	addTarget := func(f *accountLimitFixture, streamID string) func(*CommodoreServer, int) error {
		return func(s *CommodoreServer, i int) error {
			_, err := s.CreatePushTarget(ctxAs(f.userID, f.tenant, "owner"), &commodorepb.CreatePushTargetRequest{
				StreamId: streamID, Name: "raced", TargetUri: fmt.Sprintf("rtmp://live.example.com/app/raced-%d", i),
			})
			return err
		}
	}

	t.Run("api_tokens_per_tenant", func(t *testing.T) {
		f := newAccountLimitFixture(t, db)
		// Revoked and expired tokens leave room for new ones.
		f.exec(t, `INSERT INTO commodore.api_tokens (tenant_id, user_id, token_value, token_name, is_active, expires_at)
			SELECT $1::uuid, $2::uuid, $1::text || '-' || n, 'stored', n <> 1, CASE WHEN n = 2 THEN NOW() - INTERVAL '1 hour' END
			FROM generate_series(1, $3::int) n`, f.tenant, f.userID, resourcelimits.APITokensPerTenant-1)
		create := func(f *accountLimitFixture) func(*CommodoreServer, int) error {
			return func(s *CommodoreServer, i int) error {
				_, err := s.CreateAPIToken(ctxAs(f.userID, f.tenant, "owner"), &commodorepb.CreateAPITokenRequest{TokenName: fmt.Sprintf("raced-%d", i)})
				return err
			}
		}
		wantOnlyLimitFailures(t, f.race(attempts, create(f)), attempts-3, grpcutil.LimitedAPITokens)
		other := newAccountLimitFixture(t, db)
		if err := create(other)(other.replicas[0], 0); err != nil {
			t.Errorf("another tenant was refused: %v", err)
		}
	})

	t.Run("wallets_per_user", func(t *testing.T) {
		f := newAccountLimitFixture(t, db)
		f.exec(t, `INSERT INTO commodore.wallet_identities (tenant_id, user_id, chain_type, wallet_address)
			SELECT $1::uuid, $2::uuid, 'ethereum', '0x' || left(md5($2::text || n), 32) || lpad(n::text, 8, '0')
			FROM generate_series(1, $3::int) n`, f.tenant, f.userID, resourcelimits.WalletsPerUser-1)
		check := func() error {
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			return refuseWalletOverLimit(t.Context(), commodoredb.New(tx), f.tenant, f.userID)
		}
		if err := check(); err != nil {
			t.Fatalf("one wallet below the limit: %v", err)
		}
		f.exec(t, `INSERT INTO commodore.wallet_identities (tenant_id, user_id, chain_type, wallet_address)
			VALUES ($1::uuid, $2::uuid, 'ethereum', '0x' || left(md5($2::text), 32) || 'ffffffff')`, f.tenant, f.userID)
		wantResourceLimit(t, check(), grpcutil.LimitedLinkedWallets, resourcelimits.WalletsPerUser)
	})

	t.Run("targets_per_stream", func(t *testing.T) {
		f := newAccountLimitFixture(t, db)
		streamID := f.addStreams(t, 1)
		f.addTargets(t, streamID, resourcelimits.RestreamTargetsPerStream-3, true)
		wantOnlyLimitFailures(t, f.race(attempts, addTarget(f, streamID)), attempts-3, grpcutil.LimitedStreamRestreamTargets)
	})

	t.Run("targets_per_tenant", func(t *testing.T) {
		f := newAccountLimitFixture(t, db)
		f.addTargets(t, f.addStreams(t, 1), resourcelimits.RestreamTargetsPerTenant-3, true)
		// Destinations of a deleted stream are gone for the account.
		deleted := f.addStreams(t, 1)
		f.addTargets(t, deleted, 50, true)
		f.exec(t, `UPDATE commodore.streams SET deleted_at = NOW() WHERE id = $1::uuid`, deleted)
		streams := []string{f.addStreams(t, 1), f.addStreams(t, 1), f.addStreams(t, 1)}
		failures := f.race(attempts, func(s *CommodoreServer, i int) error { return addTarget(f, streams[i%len(streams)])(s, i) })
		wantOnlyLimitFailures(t, failures, attempts-3, grpcutil.LimitedTenantRestreamTargets)

		other := newAccountLimitFixture(t, db)
		if err := addTarget(other, other.addStreams(t, 1))(other.replicas[0], 0); err != nil {
			t.Errorf("another tenant was refused: %v", err)
		}
	})

	t.Run("enabling_above_the_stream_limit", func(t *testing.T) {
		f := newAccountLimitFixture(t, db)
		streamID := f.addStreams(t, 1)
		f.addTargets(t, streamID, resourcelimits.RestreamTargetsPerStream-1, true)
		uri, err := f.replicas[0].fieldEncryptor.Encrypt("rtmp://live.example.com/app/disabled")
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 5)
		for i := range ids {
			ids[i] = uuid.NewString()
			f.exec(t, `INSERT INTO commodore.push_targets (id, tenant_id, stream_id, platform, name, target_uri, is_enabled)
				VALUES ($1::uuid, $2::uuid, $3::uuid, 'custom', 'disabled', $4, FALSE)`, ids[i], f.tenant, streamID, uri)
		}
		enable, rename := true, "renamed"
		failures := f.race(len(ids), func(s *CommodoreServer, i int) error {
			_, err := s.UpdatePushTarget(ctxAs(f.userID, f.tenant, "owner"), &commodorepb.UpdatePushTargetRequest{Id: ids[i], IsEnabled: &enable})
			return err
		})
		wantOnlyLimitFailures(t, failures, len(ids)-1, grpcutil.LimitedEnabledTargets)
		// The stream holds more than the limit; editing and deleting stay open.
		if _, err := f.replicas[0].UpdatePushTarget(ctxAs(f.userID, f.tenant, "owner"), &commodorepb.UpdatePushTargetRequest{Id: ids[0], Name: &rename}); err != nil {
			t.Errorf("rename above the limit: %v", err)
		}
		if _, err := f.replicas[0].DeletePushTarget(ctxAs(f.userID, f.tenant, "owner"), &commodorepb.DeletePushTargetRequest{Id: ids[0]}); err != nil {
			t.Errorf("delete above the limit: %v", err)
		}
	})

	t.Run("streams_per_tenant", func(t *testing.T) {
		f := newAccountLimitFixture(t, db)
		f.addStreams(t, resourcelimits.StreamsPerTenant-3)
		f.exec(t, `UPDATE commodore.streams SET deleted_at = NOW() WHERE id = $1::uuid`, f.addStreams(t, 1))
		failures := f.race(attempts, func(s *CommodoreServer, i int) error {
			_, err := s.CreateStream(ctxAs(f.userID, f.tenant, "owner"), &commodorepb.CreateStreamRequest{Title: fmt.Sprintf("raced %d", i)})
			return err
		})
		wantOnlyLimitFailures(t, failures, attempts-3, grpcutil.LimitedStreams)
	})

	t.Run("wallet_signups_per_network", func(t *testing.T) {
		f := newAccountLimitFixture(t, db)
		ctx := t.Context()
		const network = "192.0.2.0"
		take := func(s *CommodoreServer, _ int) error { return s.takeWalletSignup(ctx, network) }
		failures := f.race(walletSignupBurst+attempts, take)
		if len(failures) != attempts {
			t.Fatalf("%d concurrent sign-ups refused, want %d", len(failures), attempts)
		}
		for _, err := range failures {
			if retryAfter, ok := grpcutil.SignupRateLimited(err); !ok || retryAfter > walletSignupRefill {
				t.Errorf("refusal = %v (retry %v), want a retry within %v", err, retryAfter, walletSignupRefill)
			}
		}
		if err := f.replicas[1].takeWalletSignup(ctx, "192.0.2.1"); err != nil {
			t.Errorf("another network was refused: %v", err)
		}
		f.replicas[2].returnWalletSignup(ctx, network)
		if err := take(f.replicas[0], 0); err != nil {
			t.Errorf("a returned sign-up was not available: %v", err)
		}
		if err := take(f.replicas[0], 0); err == nil {
			t.Error("returning one sign-up gave back more than one")
		}
		f.exec(t, `UPDATE commodore.wallet_signup_budgets SET full_at = full_at - $2::bigint * INTERVAL '1 second' WHERE network = $1`, network, int64(walletSignupRefill/time.Second))
		if err := take(f.replicas[0], 0); err != nil {
			t.Errorf("the budget did not refill: %v", err)
		}
		f.exec(t, `UPDATE commodore.wallet_signup_budgets SET full_at = NOW() - INTERVAL '1 second' WHERE network = $1`, network)
		if _, err := commodoredb.New(db).DeleteFullWalletSignupBudgets(context.WithoutCancel(ctx), 100); err != nil {
			t.Fatal(err)
		}
		var left int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM commodore.wallet_signup_budgets`).Scan(&left); err != nil || left != 1 {
			t.Errorf("%d budgets left (%v), want only the one still in use", left, err)
		}
	})
}
