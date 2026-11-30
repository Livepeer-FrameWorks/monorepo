//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/api_tenants/internal/database/quartermasterdb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/events"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/lib/pq"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestUpdateClusterFields_RealPG(t *testing.T) {
	db := openQuartermasterRealPG(t, "cluster-update")
	verifyUpdateClusterFields(t, db)
	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)
	server.SetEventTokenHasher(testEventTokenHasher(t))
	verifyMarketplaceChangeRollsBack(t, db, server)
}

// Quartermaster's peer queries read is_platform_official to turn private
// sources off for a cluster that contradicts itself, so changing only that
// field must refresh the signed authority of the tenants with access.
func TestPlatformOfficialChangeRefreshesAuthority_RealPG(t *testing.T) {
	db := openQuartermasterRealPG(t, "platform-official-refresh")
	const owner, id = "11111111-1111-4111-8111-1111111111f1", "official-refresh"
	seedMarketplaceOwner(t, db, owner, id)
	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)
	server.SetEventTokenHasher(testEventTokenHasher(t))
	before := readMarketplaceFlagState(t, db, id, owner)
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	if _, err := server.UpdateCluster(ctx, &quartermasterpb.UpdateClusterRequest{ClusterId: id, IsPlatformOfficial: proto.Bool(true)}); err != nil {
		t.Fatal(err)
	}
	peers, err := quartermasterdb.New(db).ListTenantEffectiveAccess(ctx, owner)
	if err != nil || len(peers) != 1 || peers[0].AllowPrivatePullSources {
		t.Fatalf("effective access = %+v, %v; want private sources off", peers, err)
	}
	if after := readMarketplaceFlagState(t, db, id, owner); after.revisions <= before.revisions {
		t.Fatalf("no authority refresh after is_platform_official changed: revisions %d -> %d", before.revisions, after.revisions)
	}
}

func TestUpdateClusterFields_RealYugabyte(t *testing.T) {
	db, ok := dockerpg.OpenSharedYugabyteBaseline(t, "quartermaster_cluster_update", "quartermaster")
	if !ok {
		t.Skip("requires shared Yugabyte contract fixture")
	}
	verifyUpdateClusterFields(t, db)
}

func verifyUpdateClusterFields(t *testing.T, db *sql.DB) {
	t.Helper()
	const cluster = "cluster-update"
	if _, err := db.Exec(`INSERT INTO quartermaster.infrastructure_clusters
		(cluster_id, cluster_name, cluster_type, base_url)
		VALUES ($1, 'Update contract', 'edge', 'https://edge.example')`, cluster); err != nil {
		t.Fatal(err)
	}
	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)
	hasher, err := events.NewTokenHasher("cluster-update-test-secret")
	if err != nil {
		t.Fatal(err)
	}
	server.SetEventTokenHasher(hasher)
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	tests := []struct {
		name string
		req  *quartermasterpb.UpdateClusterRequest
	}{
		{"enable private pulls", &quartermasterpb.UpdateClusterRequest{AllowPrivatePullSources: proto.Bool(true)}},
		{"disable private pulls", &quartermasterpb.UpdateClusterRequest{AllowPrivatePullSources: proto.Bool(false)}},
		{"database", &quartermasterpb.UpdateClusterRequest{DatabaseUrl: proto.String("postgres://db.example/media")}},
		{"periscope", &quartermasterpb.UpdateClusterRequest{PeriscopeUrl: proto.String("https://periscope.example")}},
		{"kafka", &quartermasterpb.UpdateClusterRequest{KafkaBrokers: []string{"kafka-a:9092", "kafka-b:9092"}}},
		{"streams", &quartermasterpb.UpdateClusterRequest{MaxConcurrentStreams: proto.Int32(23)}},
		{"viewers", &quartermasterpb.UpdateClusterRequest{MaxConcurrentViewers: proto.Int32(456)}},
		{"clear streams", &quartermasterpb.UpdateClusterRequest{MaxConcurrentStreams: proto.Int32(0)}},
		{"clear viewers", &quartermasterpb.UpdateClusterRequest{MaxConcurrentViewers: proto.Int32(0)}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.req.ClusterId = cluster
			resp, err := server.UpdateCluster(ctx, test.req)
			if err != nil {
				t.Fatalf("UpdateCluster field %s: %v", test.name, err)
			}
			got := resp.GetCluster()
			if test.req.AllowPrivatePullSources != nil {
				var stored bool
				if err := db.QueryRowContext(ctx, `SELECT allow_private_pull_sources FROM quartermaster.infrastructure_clusters WHERE cluster_id=$1`, cluster).Scan(&stored); err != nil || stored != test.req.GetAllowPrivatePullSources() {
					t.Fatalf("private-source write: stored=%v err=%v", stored, err)
				}
				if got.GetAllowPrivatePullSources() != test.req.GetAllowPrivatePullSources() {
					t.Fatalf("private-source readback=%v want %v", got.GetAllowPrivatePullSources(), test.req.GetAllowPrivatePullSources())
				}
				read, err := server.GetCluster(ctx, &quartermasterpb.GetClusterRequest{ClusterId: cluster})
				if err != nil || read.GetCluster().GetAllowPrivatePullSources() != stored {
					t.Fatalf("GetCluster lost stored private-source permission: response=%v err=%v", read, err)
				}
			}
			if test.req.DatabaseUrl != nil && got.GetDatabaseUrl() != test.req.GetDatabaseUrl() {
				t.Fatalf("database URL = %q", got.GetDatabaseUrl())
			}
			if test.req.PeriscopeUrl != nil && got.GetPeriscopeUrl() != test.req.GetPeriscopeUrl() {
				t.Fatalf("periscope URL = %q", got.GetPeriscopeUrl())
			}
			if len(test.req.KafkaBrokers) > 0 && !slices.Equal(got.GetKafkaBrokers(), test.req.KafkaBrokers) {
				t.Fatalf("Kafka brokers = %v", got.GetKafkaBrokers())
			}
			if test.req.MaxConcurrentStreams != nil && got.GetMaxConcurrentStreams() != test.req.GetMaxConcurrentStreams() {
				t.Fatalf("stream cap = %d", got.GetMaxConcurrentStreams())
			}
			if test.req.MaxConcurrentViewers != nil && got.GetMaxConcurrentViewers() != test.req.GetMaxConcurrentViewers() {
				t.Fatalf("viewer cap = %d", got.GetMaxConcurrentViewers())
			}
		})
	}
	var databaseURL, periscopeURL string
	var brokers pq.StringArray
	if err := db.QueryRow(`SELECT database_url, periscope_url, kafka_brokers
		FROM quartermaster.infrastructure_clusters WHERE cluster_id = $1`, cluster).
		Scan(&databaseURL, &periscopeURL, &brokers); err != nil {
		t.Fatal(err)
	}
	if databaseURL != "postgres://db.example/media" || periscopeURL != "https://periscope.example" || len(brokers) != 2 {
		t.Fatalf("stored infrastructure fields: %q %q %v", databaseURL, periscopeURL, brokers)
	}
	verifyOwnerPrivateSourceFlag(t, db, server)
	verifyPrivateSourceFactsRefreshAuthority(t, db)
	verifyMarketplaceClearsPrivateSources(t, db, server)
	verifyMarketplaceAndFlagUpdatesSerialize(t, db, server)
}

// An owner may turn the flag on only for a self-hosted customer cluster, and
// off on any cluster it owns; a service may change it on any. Reclassifying a
// managed cluster through the marketplace settings does not open it. A refused
// change leaves every other field in the request unchanged.
func verifyOwnerPrivateSourceFlag(t *testing.T, db *sql.DB, server *QuartermasterServer) {
	t.Helper()
	const owner, other = "11111111-1111-4111-8111-1111111111a1", "11111111-1111-4111-8111-1111111111a2"
	if _, err := db.Exec(`INSERT INTO quartermaster.tenants (id, name) VALUES ($1::uuid, 'Flag owner'), ($2::uuid, 'Flag other')`, owner, other); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO quartermaster.infrastructure_clusters
		(cluster_id, cluster_name, cluster_type, base_url, owner_tenant_id, cluster_class, deployment_model, is_platform_official)
		VALUES ('flag-own', 'f', 'edge', 'e', $1::uuid, 'tenant_private', 'self-hosted', false),
		       ('flag-managed', 'f', 'edge', 'e', $1::uuid, NULL, 'managed', false),
		       ('flag-market', 'f', 'edge', 'e', $1::uuid, 'third_party_marketplace', 'self-hosted', false),
		       ('flag-platform', 'f', 'edge', 'e', $1::uuid, 'platform_official', 'managed', true),
		       ('flag-official-private', 'f', 'edge', 'e', $1::uuid, 'tenant_private', 'self-hosted', true)`, owner); err != nil {
		t.Fatal(err)
	}
	ownerCtx := consentActor(owner, "flag-user", "owner")
	private := quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PRIVATE
	if _, err := server.UpdateClusterMarketplace(ownerCtx, &quartermasterpb.UpdateClusterMarketplaceRequest{
		ClusterId: "flag-managed", TenantId: owner, Visibility: &private}); err != nil {
		t.Fatal(err)
	}
	var class string
	if err := db.QueryRow(`SELECT cluster_class FROM quartermaster.infrastructure_clusters WHERE cluster_id = 'flag-managed'`).Scan(&class); err != nil || class != "tenant_private" {
		t.Fatalf("managed cluster class = %q, %v; want the owner's reclassification", class, err)
	}
	set := func(ctx context.Context, id string, allow bool) (bool, string, error) {
		_, err := server.UpdateCluster(ctx, &quartermasterpb.UpdateClusterRequest{
			ClusterId: id, ClusterName: proto.String("renamed"), AllowPrivatePullSources: proto.Bool(allow)})
		var flag bool
		var name string
		if scanErr := db.QueryRow(`SELECT allow_private_pull_sources, cluster_name FROM quartermaster.infrastructure_clusters WHERE cluster_id = $1`, id).Scan(&flag, &name); scanErr != nil {
			t.Fatal(scanErr)
		}
		return flag, name, err
	}
	if flag, name, err := set(consentActor(other, "flag-user", "owner"), "flag-own", true); status.Code(err) != codes.PermissionDenied || flag || name != "f" {
		t.Fatalf("another tenant's change = %v %q, %v", flag, name, err)
	}
	serviceCtx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	for id, ownerMayEnable := range map[string]bool{
		"flag-own": true, "flag-market": true,
		"flag-managed": false, "flag-platform": false, "flag-official-private": false,
	} {
		flag, name, err := set(ownerCtx, id, true)
		if ownerMayEnable && (err != nil || !flag || name != "renamed") {
			t.Fatalf("owner turning on %s = %v %q, %v", id, flag, name, err)
		}
		if !ownerMayEnable && (status.Code(err) != codes.PermissionDenied || flag || name != "f") {
			t.Fatalf("owner turning on %s = %v %q, %v; want the whole change refused", id, flag, name, err)
		}
		if flag, _, err = set(serviceCtx, id, true); err != nil || !flag {
			t.Fatalf("service turning on %s = %v, %v", id, flag, err)
		}
		if flag, _, err = set(ownerCtx, id, false); err != nil || flag {
			t.Fatalf("owner turning off %s = %v, %v", id, flag, err)
		}
	}
}

type marketplaceFlagState struct {
	class, visibility string
	flag              bool
	revisions         int64
}

func readMarketplaceFlagState(t *testing.T, db *sql.DB, id, owner string) marketplaceFlagState {
	t.Helper()
	var out marketplaceFlagState
	if err := db.QueryRow(`SELECT COALESCE(cluster_class, ''), COALESCE(visibility, ''), allow_private_pull_sources,
		(SELECT COALESCE(SUM(revision), 0) FROM quartermaster.media_authority_refresh_outbox WHERE tenant_id = $2::uuid)
		FROM quartermaster.infrastructure_clusters WHERE cluster_id = $1`, id, owner).
		Scan(&out.class, &out.visibility, &out.flag, &out.revisions); err != nil {
		t.Fatal(err)
	}
	return out
}

// seedMarketplaceOwner inserts a provider and a flagged self-hosted private
// cluster that it has access to.
func seedMarketplaceOwner(t *testing.T, db *sql.DB, owner, id string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO quartermaster.tenants (id, name, is_provider) VALUES ($1::uuid, 'Marketplace owner', true)`, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO quartermaster.infrastructure_clusters
		(cluster_id, cluster_name, cluster_type, base_url, owner_tenant_id, cluster_class, visibility, deployment_model, is_platform_official, allow_private_pull_sources)
		VALUES ($2, 'm', 'edge', 'e', $1::uuid, 'tenant_private', 'private', 'self-hosted', false, true)`, owner, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO quartermaster.tenant_cluster_access (tenant_id, cluster_id, access_source, subscription_status, is_active)
		VALUES ($1::uuid, $2, 'owner', 'active', true)`, owner, id); err != nil {
		t.Fatal(err)
	}
}

func setMarketplaceVisibility(server *QuartermasterServer, owner, id string, visibility quartermasterpb.ClusterVisibility) error {
	_, err := server.UpdateClusterMarketplace(consentActor(owner, "marketplace-user", "owner"), &quartermasterpb.UpdateClusterMarketplaceRequest{
		ClusterId: id, TenantId: owner, Visibility: &visibility})
	return err
}

func setOwnerPrivateSourceFlag(server *QuartermasterServer, owner, id string, allow bool) error {
	_, err := server.UpdateCluster(consentActor(owner, "marketplace-user", "owner"), &quartermasterpb.UpdateClusterRequest{
		ClusterId: id, AllowPrivatePullSources: proto.Bool(allow)})
	return err
}

// Entering the marketplace clears the flag; a change inside it or back to
// private keeps the owner's later choice and the subscribers' access rows.
func verifyMarketplaceClearsPrivateSources(t *testing.T, db *sql.DB, server *QuartermasterServer) {
	t.Helper()
	const owner, subscriber, id = "11111111-1111-4111-8111-1111111111c1", "11111111-1111-4111-8111-1111111111c2", "marketplace-clear"
	public, unlisted := quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PUBLIC, quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_UNLISTED
	seedMarketplaceOwner(t, db, owner, id)
	before := readMarketplaceFlagState(t, db, id, owner)
	if err := setMarketplaceVisibility(server, owner, id, public); err != nil {
		t.Fatal(err)
	}
	entered := readMarketplaceFlagState(t, db, id, owner)
	if entered.class != "third_party_marketplace" || entered.visibility != "public" || entered.flag || entered.revisions <= before.revisions {
		t.Fatalf("after entering the marketplace: %+v, before %+v", entered, before)
	}
	if err := setOwnerPrivateSourceFlag(server, owner, id, true); err != nil {
		t.Fatalf("owner turning the flag on in the marketplace: %v", err)
	}
	enabled := readMarketplaceFlagState(t, db, id, owner)
	if !enabled.flag || enabled.revisions <= entered.revisions {
		t.Fatalf("turning the flag on queued no refresh or did not apply: %+v", enabled)
	}
	if err := setMarketplaceVisibility(server, owner, id, unlisted); err != nil {
		t.Fatal(err)
	}
	if kept := readMarketplaceFlagState(t, db, id, owner); kept.visibility != "unlisted" || !kept.flag {
		t.Fatalf("an update inside the marketplace changed the flag: %+v", kept)
	}
	if _, err := db.Exec(`INSERT INTO quartermaster.tenant_cluster_access (tenant_id, cluster_id, access_source, subscription_status, is_active)
		VALUES ($1::uuid, $2, 'marketplace_subscription', 'active', true)`, subscriber, id); err != nil {
		t.Fatal(err)
	}
	if err := setMarketplaceVisibility(server, owner, id, quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PRIVATE); err != nil {
		t.Fatal(err)
	}
	var active bool
	if err := db.QueryRow(`SELECT is_active AND subscription_status = 'active' AND access_source = 'marketplace_subscription'
		FROM quartermaster.tenant_cluster_access WHERE tenant_id = $1::uuid AND cluster_id = $2`, subscriber, id).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if private := readMarketplaceFlagState(t, db, id, owner); private.class != "tenant_private" || !private.flag || !active {
		t.Fatalf("back to private: %+v, subscriber active=%v", private, active)
	}
}

// Whichever of the two concurrent updates commits first, the flag the cluster
// had while private is never left on a marketplace cluster. Only a turn-on that
// applies after the class change leaves it on.
func verifyMarketplaceAndFlagUpdatesSerialize(t *testing.T, db *sql.DB, server *QuartermasterServer) {
	t.Helper()
	ctx := context.Background()
	class, visibility, on := "third_party_marketplace", "public", true
	for _, tc := range []struct {
		name, owner, id string
		first           func(q *quartermasterdb.Queries, owner, id string) error
		second          func(owner, id string) error
		wantFlag        bool
	}{
		{"flag first", "11111111-1111-4111-8111-1111111111d1", "serialize-flag-first",
			func(q *quartermasterdb.Queries, _, id string) error {
				_, err := q.UpdateClusterFields(ctx, id, quartermasterdb.ClusterUpdate{AllowPrivatePullSources: &on, OnlySelfHostedCustomer: true})
				return err
			},
			func(owner, id string) error {
				return setMarketplaceVisibility(server, owner, id, quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PUBLIC)
			}, false},
		{"marketplace first", "11111111-1111-4111-8111-1111111111d2", "serialize-marketplace-first",
			func(q *quartermasterdb.Queries, owner, id string) error {
				_, err := q.UpdateMarketplace(ctx, quartermasterdb.UpdateMarketplaceParams{
					ClusterID: id, OwnerTenantID: owner, Visibility: &visibility, ClusterClass: &class})
				return err
			},
			func(owner, id string) error { return setOwnerPrivateSourceFlag(server, owner, id, true) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedMarketplaceOwner(t, db, tc.owner, tc.id)
			if tc.name == "flag first" {
				if _, err := db.Exec(`UPDATE quartermaster.infrastructure_clusters SET allow_private_pull_sources = false WHERE cluster_id = $1`, tc.id); err != nil {
					t.Fatal(err)
				}
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback() //nolint:errcheck // a committed transaction has nothing to roll back
			if err := tc.first(quartermasterdb.New(tx), tc.owner, tc.id); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- tc.second(tc.owner, tc.id) }()
			select {
			case err := <-done:
				t.Fatalf("the second update finished while the first held the row: %v", err)
			case <-time.After(500 * time.Millisecond):
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if got := readMarketplaceFlagState(t, db, tc.id, tc.owner); got.class != class || got.flag != tc.wantFlag {
				t.Fatalf("final state %+v, want flag=%v", got, tc.wantFlag)
			}
		})
	}
}

// A failure of the write itself, or of a later step in its transaction, leaves
// the class, visibility, flag and refresh queue as they were.
func verifyMarketplaceChangeRollsBack(t *testing.T, db *sql.DB, server *QuartermasterServer) {
	t.Helper()
	const owner, id = "11111111-1111-4111-8111-1111111111e1", "marketplace-rollback"
	seedMarketplaceOwner(t, db, owner, id)
	if _, err := db.Exec(`CREATE FUNCTION quartermaster.test_fail_write() RETURNS TRIGGER LANGUAGE plpgsql AS
		$$ BEGIN RAISE EXCEPTION 'test write failure'; END $$`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ step, trigger string }{
		{"cluster write", `AFTER UPDATE ON quartermaster.infrastructure_clusters`},
		{"outbox event", `BEFORE INSERT ON quartermaster.service_event_outbox`},
	} {
		before := readMarketplaceFlagState(t, db, id, owner)
		table := tc.trigger[strings.LastIndex(tc.trigger, " ")+1:]
		if _, err := db.Exec(`CREATE TRIGGER test_fail_write ` + tc.trigger + ` FOR EACH ROW EXECUTE FUNCTION quartermaster.test_fail_write()`); err != nil {
			t.Fatal(err)
		}
		err := setMarketplaceVisibility(server, owner, id, quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PUBLIC)
		if _, dropErr := db.Exec(`DROP TRIGGER test_fail_write ON ` + table); dropErr != nil {
			t.Fatal(dropErr)
		}
		if err == nil || !strings.Contains(err.Error(), "test write failure") {
			t.Fatalf("%s: error = %v, want the injected failure", tc.step, err)
		}
		if after := readMarketplaceFlagState(t, db, id, owner); after != before || !after.flag || after.class != "tenant_private" {
			t.Fatalf("%s: state %+v, want unchanged %+v", tc.step, after, before)
		}
	}
	if err := setMarketplaceVisibility(server, owner, id, quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PUBLIC); err != nil {
		t.Fatal(err)
	}
	if got := readMarketplaceFlagState(t, db, id, owner); got.class != "third_party_marketplace" || got.flag {
		t.Fatalf("after the failures were removed: %+v", got)
	}
}

// Every stored fact the private-source rule reads, and the access row, queues a
// refresh of the signed authority of the tenants with access.
func verifyPrivateSourceFactsRefreshAuthority(t *testing.T, db *sql.DB) {
	t.Helper()
	const tenant, newOwner = "11111111-1111-4111-8111-1111111111b1", "11111111-1111-4111-8111-1111111111b2"
	if _, err := db.Exec(`INSERT INTO quartermaster.tenants (id, name) VALUES ($1::uuid, 'Refresh'), ($2::uuid, 'Refresh owner')`, tenant, newOwner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO quartermaster.infrastructure_clusters
		(cluster_id, cluster_name, cluster_type, base_url, owner_tenant_id, cluster_class, allow_private_pull_sources)
		VALUES ('refresh', 'r', 'edge', 'e', $1::uuid, 'tenant_private', true)`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO quartermaster.tenant_cluster_access (tenant_id, cluster_id, access_source, subscription_status, is_active)
		VALUES ($1::uuid, 'refresh', 'owner', 'active', true)`, tenant); err != nil {
		t.Fatal(err)
	}
	revisions := func() int64 {
		t.Helper()
		var sum int64
		if err := db.QueryRow(`SELECT COALESCE(SUM(revision), 0) FROM quartermaster.media_authority_refresh_outbox WHERE tenant_id = $1::uuid`, tenant).Scan(&sum); err != nil {
			t.Fatal(err)
		}
		return sum
	}
	for _, change := range []string{
		`UPDATE quartermaster.infrastructure_clusters SET allow_private_pull_sources = false WHERE cluster_id = 'refresh'`,
		`UPDATE quartermaster.infrastructure_clusters SET cluster_class = 'third_party_marketplace' WHERE cluster_id = 'refresh'`,
		`UPDATE quartermaster.infrastructure_clusters SET owner_tenant_id = '` + newOwner + `'::uuid WHERE cluster_id = 'refresh'`,
		`UPDATE quartermaster.tenant_cluster_access SET is_active = false WHERE cluster_id = 'refresh'`,
	} {
		before := revisions()
		if _, err := db.Exec(change); err != nil {
			t.Fatal(err)
		}
		if after := revisions(); after <= before {
			t.Fatalf("no authority refresh after %q: revisions %d -> %d", change, before, after)
		}
	}
}
