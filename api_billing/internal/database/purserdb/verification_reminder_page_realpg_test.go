//go:build schema_verify

package purserdb

import (
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
)

func TestVerificationReminderPageWalksTheSignUpWindow_RealPG(t *testing.T) {
	verifyVerificationReminderPageWalk(t, startQueryCatalogRealPG(t))
}

// Purser's declared layout is colocated, so under the contract fixture this
// runs on a colocated database, where the engine answers a key-order lower
// bound written as a row comparison with an empty scan.
func TestVerificationReminderPageWalksTheSignUpWindow_RealYugabyte(t *testing.T) {
	db := startQueryCatalogRealYugabyte(t)
	if os.Getenv(dockerpg.SharedYugabyteDSNEnv) != "" && os.Getenv(dockerpg.SharedYugabyteLayoutEnv) != "distributed" {
		var colocated bool
		if err := db.QueryRowContext(t.Context(), `SELECT yb_is_database_colocated()`).Scan(&colocated); err != nil {
			t.Fatal(err)
		}
		if !colocated {
			t.Fatal("the purser baseline database is not colocated; this contract covers the declared colocated layout")
		}
	}
	verifyVerificationReminderPageWalk(t, db)
}

// The sweep pages from the epoch cursor through every sign-up between one and
// fourteen days old that is not cancelled, in sign-up order, and skips the
// rest.
func verifyVerificationReminderPageWalk(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	tier := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO purser.billing_tiers (id, tier_name, display_name, tier_level)
VALUES ($1::text::uuid, 'reminder-window-' || $1::text, 'Reminder window', 1)`, tier); err != nil {
		t.Fatal(err)
	}
	insert := func(age time.Duration, status string) string {
		t.Helper()
		tenant := uuid.NewString()
		if _, err := db.ExecContext(ctx, `INSERT INTO purser.tenant_subscriptions (tenant_id, tier_id, status, created_at)
VALUES ($1::text::uuid, $2::text::uuid, $3, (NOW() - make_interval(secs => $4))::timestamp)`, tenant, tier, status, age.Seconds()); err != nil {
			t.Fatal(err)
		}
		return tenant
	}
	var want []string
	for n := 0; n < 2*verificationReminderTestPageSize+7; n++ {
		want = append(want, insert(48*time.Hour+time.Duration(n)*time.Minute, "active"))
	}
	insert(50*time.Hour, "cancelled")
	insert(time.Hour, "active")
	insert(20*24*time.Hour, "active")
	inWindow := make(map[string]bool, len(want))
	for _, tenant := range want {
		inWindow[tenant] = true
	}
	// Production analyzes the table (Yugabyte's auto-analyze), and only with
	// statistics does the planner walk the reminder window index.
	if _, err := db.ExecContext(ctx, `ANALYZE purser.tenant_subscriptions`); err != nil {
		t.Fatal(err)
	}
	var plan string
	if err := db.QueryRowContext(ctx, `EXPLAIN (COSTS OFF, FORMAT JSON) `+listVerificationReminderPage, time.Unix(0, 0).UTC(), uuid.Nil).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "idx_tenant_subscriptions_reminder_window") {
		t.Fatalf("the page does not walk idx_tenant_subscriptions_reminder_window:\n%s", plan)
	}

	q := New(db)
	cursor := ListVerificationReminderPageParams{AfterCreatedAt: time.Unix(0, 0).UTC()}
	var got []string
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("the walk did not reach the end of the sign-up window")
		}
		page, err := q.ListVerificationReminderPage(ctx, cursor)
		if err != nil {
			t.Fatal(err)
		}
		if pages == 0 && len(page) != verificationReminderTestPageSize {
			t.Fatalf("the first page holds %d rows, want a full page of %d", len(page), verificationReminderTestPageSize)
		}
		for _, row := range page {
			if inWindow[row.TenantID] {
				got = append(got, row.TenantID)
			}
		}
		if len(page) < verificationReminderTestPageSize {
			break
		}
		last := page[len(page)-1]
		cursor = ListVerificationReminderPageParams{AfterCreatedAt: last.CreatedAt.Time, AfterTenantID: uuid.MustParse(last.TenantID)}
	}
	// want was inserted from the newest sign-up to the oldest.
	for i, j := 0, len(want)-1; i < j; i, j = i+1, j-1 {
		want[i], want[j] = want[j], want[i]
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("the walk returned %d of the %d sign-ups in the window, or out of sign-up order:\ngot  %v\nwant %v", len(got), len(want), got, want)
	}
}

// verificationReminderTestPageSize is the LIMIT of ListVerificationReminderPage.
const verificationReminderTestPageSize = 50
