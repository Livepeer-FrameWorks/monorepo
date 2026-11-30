package quartermasterdb

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// The class change to the marketplace clears the private-source flag in one
// statement; a change to private leaves the flag out of the statement.
func TestUpdateMarketplaceClearsPrivateSourcesWithTheClass(t *testing.T) {
	for class, want := range map[string]string{
		"third_party_marketplace": `SET cluster_class = .*, allow_private_pull_sources = CASE WHEN COALESCE\(cluster_class, ''\) NOT IN \('platform_official', 'third_party_marketplace'\) THEN false ELSE allow_private_pull_sources END, updated_at = NOW\(\) WHERE cluster_id = \$2 AND owner_tenant_id = \$3::uuid$`,
		"tenant_private":          `SET cluster_class = [^,]*, updated_at = NOW\(\) WHERE cluster_id = \$2 AND owner_tenant_id = \$3::uuid$`,
	} {
		t.Run(class, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectExec(want).WithArgs(class, "cluster", "owner").WillReturnResult(sqlmock.NewResult(0, 1))
			if _, err := New(db).UpdateMarketplace(context.Background(), UpdateMarketplaceParams{ClusterID: "cluster", OwnerTenantID: "owner", ClusterClass: &class}); err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestListTenantClusterAccessPageExcludesInactiveGrants(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectQuery(`SELECT COUNT\(\*\).*a\.tenant_id = \$1 AND a\.is_active = true AND c\.is_active = true`).
		WithArgs("tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(`SELECT c\.cluster_id.*a\.tenant_id = \$1 AND a\.is_active = true AND c\.is_active = true`).
		WithArgs("tenant-1", 21).
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "cluster_name", "access_level", "resource_limits", "allow_private_pull_sources",
			"owner_tenant_id", "cluster_class", "is_platform_official", "access_current", "created_at", "id"}))

	rows, total, err := New(db).ListTenantClusterAccessPage(context.Background(), SimplePageFilter{ScopeID: "tenant-1", Limit: 21})
	if err != nil {
		t.Fatal(err)
	}
	if total != 0 || len(rows) != 0 {
		t.Fatalf("inactive-only result = total %d rows %d, want empty", total, len(rows))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
