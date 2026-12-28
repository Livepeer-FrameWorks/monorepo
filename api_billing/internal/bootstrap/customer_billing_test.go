package bootstrap

import (
	"context"
	"database/sql"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// fakeQM is a minimal QMBootstrapClient for unit tests. It records the calls
// the reconciler made and returns canned results.
type fakeQM struct {
	tenantUUIDs map[string]string
	official    []string // official edge clusters
	// officialControl are official clusters that cannot be a tenant's
	// primary, such as a central control cluster.
	officialControl []string
	// db, when set, fails a call made while a transaction is open on it.
	db         *sql.DB
	insideOpen int
}

func (f *fakeQM) call() {
	if f.db != nil && f.db.Stats().InUse > 0 {
		f.insideOpen++
	}
}

func (f *fakeQM) Resolve(_ context.Context, alias string) (string, error) {
	f.call()
	id, ok := f.tenantUUIDs[alias]
	if !ok {
		return "", &qmAliasErr{alias: alias}
	}
	return id, nil
}

func (f *fakeQM) PlatformOfficialClusters(_ context.Context) (map[string]bool, error) {
	f.call()
	out := make(map[string]bool, len(f.official)+len(f.officialControl))
	for _, id := range f.official {
		out[id] = true
	}
	for _, id := range f.officialControl {
		out[id] = false
	}
	return out, nil
}

type qmAliasErr struct{ alias string }

func (e *qmAliasErr) Error() string { return "alias not found: " + e.alias }

// TestReconcileCustomerBilling_PlatformOfficialIntersection is the regression
// the auditor flagged: a `cluster_pricing` row for a private customer cluster
// must NOT be auto-granted to a derived-access tenant. Eligibility is the
// intersection of (a) platform-official set from QM, (b) priced clusters, (c)
// tier-qualified.
func TestReconcileCustomerBilling_PlatformOfficialIntersection(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	tenantUUID := "11111111-1111-1111-1111-111111111111"
	tierUUID := "22222222-2222-2222-2222-222222222222"
	mock.ExpectBegin()
	mock.ExpectQuery("LockTenantSubscriptionForProviderChange").WithArgs(tenantUUID).WillReturnError(sql.ErrNoRows)

	// Tier resolution.
	mock.ExpectQuery(`SELECT id, COALESCE\(tier_level, 0\)::integer AS tier_level, currency[\s\S]+FROM purser\.billing_tiers[\s\S]+WHERE tier_name = \$1`).
		WithArgs("starter").
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "currency"}).AddRow(tierUUID, int32(1), "EUR"))

	// Subscription probe → not present → insert.
	mock.ExpectQuery(regexp.QuoteMeta("FROM purser.tenant_subscriptions")).
		WithArgs(tenantUUID).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO purser.tenant_subscriptions")).
		WillReturnResult(sqlmock.NewResult(0, 1))

	// Prepaid balance.
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO purser.prepaid_balances")).
		WillReturnResult(sqlmock.NewResult(0, 1))

	// Eligibility query: ANY(platform-official ids), tier-qualified.
	// QM reports core-1 and core-2 as official. cluster_pricing has both of
	// those plus private-3. The query is filtered by ANY(official) so
	// private-3 must not appear in results; the test sets up rows for the
	// two official clusters at tier_level<=1.
	mock.ExpectQuery(regexp.QuoteMeta("FROM purser.cluster_pricing")).
		WithArgs(sqlmock.AnyArg(), int32(1)).
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "required_tier_level"}).
			AddRow("core-1", int32(0)).
			AddRow("core-2", int32(1)))

	qm := &fakeQM{
		tenantUUIDs: map[string]string{"acme": tenantUUID},
		official:    []string{"core-1", "core-2"}, // private-3 is intentionally absent
		db:          db,
	}
	entries := []CustomerBilling{{
		Tenant: TenantRef{Ref: "quartermaster.tenants[acme]"},
		Model:  "prepaid",
		Tier:   "starter",
	}}

	mock.ExpectCommit()
	res, post, err := ReconcileCustomerBilling(context.Background(), db, entries, qm, nil)
	if err != nil {
		t.Fatalf("ReconcileCustomerBilling: %v", err)
	}
	if qm.insideOpen != 0 {
		t.Errorf("Quartermaster was asked %d times while the reconcile's transaction was open", qm.insideOpen)
	}
	if len(res.Created) != 1 {
		t.Errorf("expected 1 created subscription, got %v", res)
	}

	// Post-commit: one grant per official cluster + one set-primary + one
	// deployment-tier stamp.
	wantGrants := map[string]bool{"core-1": false, "core-2": false}
	gotPrimary := ""
	gotTier := ""
	for _, op := range post {
		switch op.Kind {
		case PostCommitGrantClusterAccess:
			if op.ClusterID == "private-3" {
				t.Errorf("private cluster leaked into derived access ops")
			}
			if _, ok := wantGrants[op.ClusterID]; ok {
				wantGrants[op.ClusterID] = true
			}
		case PostCommitSetPrimaryCluster:
			gotPrimary = op.ClusterID
		case PostCommitSetDeploymentTier:
			gotTier = op.Tier
		}
	}
	for cluster, seen := range wantGrants {
		if !seen {
			t.Errorf("expected grant op for %q, did not find it", cluster)
		}
	}
	if gotTier != "starter" {
		t.Errorf("expected set-deployment-tier op with tier \"starter\", got %q", gotTier)
	}
	// core-2 has the highest required_tier_level, so it is the primary.
	if gotPrimary != "core-2" {
		t.Errorf("expected set-primary core-2, got %q", gotPrimary)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

// TestReconcileCustomerBilling_PrimaryIsAnEdgeCluster covers a platform-
// official, priced control cluster (the stack's central-primary) ranked ahead
// of the edge: Quartermaster refuses a non-edge primary, so bootstrap must
// still grant the control cluster but pick the edge as primary.
func TestReconcileCustomerBilling_PrimaryIsAnEdgeCluster(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	tenantUUID := "11111111-1111-1111-1111-111111111111"
	tierUUID := "22222222-2222-2222-2222-222222222222"
	mock.ExpectBegin()
	mock.ExpectQuery("LockTenantSubscriptionForProviderChange").WithArgs(tenantUUID).WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`SELECT id, COALESCE\(tier_level, 0\)::integer AS tier_level, currency[\s\S]+FROM purser\.billing_tiers[\s\S]+WHERE tier_name = \$1`).
		WithArgs("developer").
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "currency"}).AddRow(tierUUID, int32(1), "EUR"))
	mock.ExpectQuery(regexp.QuoteMeta("FROM purser.tenant_subscriptions")).
		WithArgs(tenantUUID).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO purser.tenant_subscriptions")).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(regexp.QuoteMeta("FROM purser.cluster_pricing")).
		WithArgs(sqlmock.AnyArg(), int32(1)).
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "required_tier_level"}).
			AddRow("central-primary", int32(0)).
			AddRow("media-b", int32(0)).
			AddRow("media-a", int32(0)))
	mock.ExpectCommit()

	qm := &fakeQM{
		tenantUUIDs:     map[string]string{"stack-qa": tenantUUID},
		official:        []string{"media-a", "media-b"},
		officialControl: []string{"central-primary"},
	}
	entries := []CustomerBilling{{
		Tenant: TenantRef{Ref: "quartermaster.tenants[stack-qa]"},
		Model:  "postpaid", Tier: "developer", ClusterAccess: "derived",
	}}
	_, post, err := ReconcileCustomerBilling(context.Background(), db, entries, qm, nil)
	if err != nil {
		t.Fatalf("ReconcileCustomerBilling: %v", err)
	}

	granted := map[string]bool{}
	var primaries []PostCommitOp
	for _, op := range post {
		switch op.Kind {
		case PostCommitGrantClusterAccess:
			granted[op.ClusterID] = true
		case PostCommitSetPrimaryCluster:
			primaries = append(primaries, op)
		}
	}
	for _, id := range []string{"central-primary", "media-a", "media-b"} {
		if !granted[id] {
			t.Errorf("eligible cluster %q not granted; grants=%v", id, granted)
		}
	}
	if len(primaries) != 1 {
		t.Fatalf("set-primary ops = %+v, want exactly one", primaries)
	}
	if primaries[0].ClusterID != "media-a" {
		t.Errorf("set-primary cluster = %q, want the first edge media-a", primaries[0].ClusterID)
	}
	if got := strings.Join(primaries[0].PrimaryCandidates, ","); got != "media-a,media-b" {
		t.Errorf("primary candidates = %q, want media-a,media-b", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

// TestReconcileCustomerBilling_ClusterAccessNone exercises the operator opt-out
// path: no eligibility query, no post-commit ops.
func TestReconcileCustomerBilling_ClusterAccessNone(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	tenantUUID := "11111111-1111-1111-1111-111111111111"
	tierUUID := "22222222-2222-2222-2222-222222222222"
	mock.ExpectBegin()
	mock.ExpectQuery("LockTenantSubscriptionForProviderChange").WithArgs(tenantUUID).WillReturnError(sql.ErrNoRows)

	mock.ExpectQuery(`SELECT id, COALESCE\(tier_level, 0\)::integer AS tier_level, currency[\s\S]+FROM purser\.billing_tiers[\s\S]+WHERE tier_name = \$1`).
		WithArgs("enterprise").
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "currency"}).AddRow(tierUUID, int32(5), "EUR"))
	mock.ExpectQuery(regexp.QuoteMeta("FROM purser.tenant_subscriptions")).
		WithArgs(tenantUUID).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO purser.tenant_subscriptions")).
		WillReturnResult(sqlmock.NewResult(0, 1))

	qm := &fakeQM{
		tenantUUIDs: map[string]string{"acme": tenantUUID},
		official:    []string{"core-1"},
	}
	entries := []CustomerBilling{{
		Tenant:        TenantRef{Ref: "quartermaster.tenants[acme]"},
		Model:         "postpaid",
		Tier:          "enterprise",
		ClusterAccess: "none",
	}}

	mock.ExpectCommit()
	_, post, err := ReconcileCustomerBilling(context.Background(), db, entries, qm, nil)
	if err != nil {
		t.Fatalf("ReconcileCustomerBilling: %v", err)
	}
	// cluster_access=none suppresses access ops, but the deployment-tier stamp
	// is billing state, not cluster entitlement — it is still emitted.
	if len(post) != 1 || post[0].Kind != PostCommitSetDeploymentTier || post[0].Tier != "enterprise" {
		t.Errorf("cluster_access=none should emit only the deployment-tier stamp, got %v", post)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

func TestReconcileCustomerBilling_EntitlementOverrides(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	tenantUUID := "11111111-1111-1111-1111-111111111111"
	tierUUID := "22222222-2222-2222-2222-222222222222"
	mock.ExpectBegin()
	mock.ExpectQuery("LockTenantSubscriptionForProviderChange").WithArgs(tenantUUID).WillReturnRows(sqlmock.NewRows([]string{"subscription_id", "tier_id", "status", "billing_model", "stripe_subscription_id", "mollie_subscription_id", "pending_reason", "free_fallback_provider_stopping", "free_fallback_provider_ended_at"}).AddRow("sub", tierUUID, "active", "postpaid", nil, nil, nil, false, nil))
	mock.ExpectQuery("IsTenantBillingClosed").WillReturnRows(sqlmock.NewRows([]string{"closed"}).AddRow(false))
	mock.ExpectQuery("GetSubscriptionOperatorGrant").WithArgs(tenantUUID).WillReturnError(sql.ErrNoRows)
	subscriptionUUID := "33333333-3333-3333-3333-333333333333"

	mock.ExpectQuery(`SELECT id, COALESCE\(tier_level, 0\)::integer AS tier_level, currency[\s\S]+FROM purser\.billing_tiers[\s\S]+WHERE tier_name = \$1`).
		WithArgs("free").
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "currency"}).AddRow(tierUUID, int32(1), "EUR"))
	mock.ExpectQuery("HasPendingTierUpgrade").WithArgs(tenantUUID).WillReturnRows(sqlmock.NewRows([]string{"pending"}).AddRow(false))
	mock.ExpectQuery(regexp.QuoteMeta("FROM purser.tenant_subscriptions")).
		WithArgs(tenantUUID).
		WillReturnRows(sqlmock.NewRows([]string{"tier_id", "billing_model"}).AddRow(tierUUID, "postpaid"))
	mock.ExpectQuery(`SELECT id[\s\S]+FROM purser\.tenant_subscriptions[\s\S]+WHERE tenant_id = \$1::text::uuid`).
		WithArgs(tenantUUID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(subscriptionUUID))
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM purser.subscription_entitlement_overrides")).
		WithArgs(subscriptionUUID).
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO purser.subscription_entitlement_overrides")).
		WithArgs(subscriptionUUID, "max_concurrent_streams", []byte("0")).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO purser.subscription_entitlement_overrides")).
		WithArgs(subscriptionUUID, "max_concurrent_viewers", []byte("0")).
		WillReturnResult(sqlmock.NewResult(0, 1))

	qm := &fakeQM{tenantUUIDs: map[string]string{"frameworks": tenantUUID}}
	entries := []CustomerBilling{{
		Tenant:        TenantRef{Ref: "quartermaster.system_tenant"},
		Model:         "postpaid",
		Tier:          "free",
		ClusterAccess: "none",
		EntitlementOverrides: map[string]any{
			"max_concurrent_streams": 0,
			"max_concurrent_viewers": 0,
		},
	}}

	mock.ExpectCommit()
	res, post, err := ReconcileCustomerBilling(context.Background(), db, entries, qm, nil)
	if err != nil {
		t.Fatalf("ReconcileCustomerBilling: %v", err)
	}
	if len(post) != 1 || post[0].Kind != PostCommitSetDeploymentTier || post[0].Tier != "free" {
		t.Fatalf("cluster_access=none should emit only the deployment-tier stamp, got %v", post)
	}
	if len(res.Noop) != 1 || res.Noop[0] != "frameworks" {
		t.Fatalf("expected noop system tenant subscription, got %+v", res)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

// A billing model change on an existing tenant closes its running period with
// a statement or invoice, which only the operator tier assignment writes, so
// desired state that declares another model is refused, not applied.
func TestReconcileCustomerBilling_RefusesBillingModelSwitch(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	tenantUUID := "11111111-1111-1111-1111-111111111111"
	tierUUID := "22222222-2222-2222-2222-222222222222"
	mock.ExpectBegin()
	mock.ExpectQuery("LockTenantSubscriptionForProviderChange").WithArgs(tenantUUID).WillReturnRows(sqlmock.NewRows([]string{"subscription_id", "tier_id", "status", "billing_model", "stripe_subscription_id", "mollie_subscription_id", "pending_reason", "free_fallback_provider_stopping", "free_fallback_provider_ended_at"}).AddRow("sub", tierUUID, "active", "postpaid", nil, nil, nil, false, nil))
	mock.ExpectQuery("IsTenantBillingClosed").WillReturnRows(sqlmock.NewRows([]string{"closed"}).AddRow(false))
	mock.ExpectQuery("GetSubscriptionOperatorGrant").WithArgs(tenantUUID).WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`SELECT id, COALESCE\(tier_level, 0\)::integer AS tier_level, currency[\s\S]+FROM purser\.billing_tiers[\s\S]+WHERE tier_name = \$1`).
		WithArgs("payg").
		WillReturnRows(sqlmock.NewRows([]string{"id", "tier_level", "currency"}).AddRow(tierUUID, int32(0), "EUR"))
	mock.ExpectQuery("HasPendingTierUpgrade").WithArgs(tenantUUID).WillReturnRows(sqlmock.NewRows([]string{"pending"}).AddRow(false))

	qm := &fakeQM{tenantUUIDs: map[string]string{"acme": tenantUUID}}
	mock.ExpectCommit()
	result, _, err := ReconcileCustomerBilling(context.Background(), db, []CustomerBilling{{
		Tenant: TenantRef{Ref: "quartermaster.tenants[acme]"}, Model: "prepaid", Tier: "payg", ClusterAccess: "none",
	}}, qm, nil)
	if err != nil || len(result.Deferred) != 1 || !regexp.MustCompile(`runs postpaid billing; desired state declares prepaid`).MatchString(result.Deferred[0].Reason) {
		t.Fatalf("ReconcileCustomerBilling result=%+v error=%v, want just this tenant deferred", result, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}
