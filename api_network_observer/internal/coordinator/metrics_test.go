package coordinator

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"frameworks/api_network_observer/internal/store"
	"github.com/DATA-DOG/go-sqlmock"
)

// The scrape reads the maintained rejection counts, never a count over the
// retained inbox rows, so its cost does not grow with the evidence backlog.
func TestMetricsReadRejectionCountsWithoutCountingInbox(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const tenant = "11111111-1111-4111-8111-111111111111"
	mock.ExpectQuery(regexp.QuoteMeta("FROM network_observer.observation_inbox WHERE tenant_id=$1 AND status='pending'")).WithArgs(tenant).
		WillReturnRows(sqlmock.NewRows([]string{"observer_id", "count", "age"}))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT observer_id,error_code,records FROM network_observer.inbox_rejections WHERE tenant_id=$1")).WithArgs(tenant).
		WillReturnRows(sqlmock.NewRows([]string{"observer_id", "error_code", "records"}).AddRow("site", "CLOCK_INVALID", 101))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT document FROM network_observer.observers WHERE tenant_id=$1")).WithArgs(tenant).
		WillReturnRows(sqlmock.NewRows([]string{"document"}))
	api := &API{Store: &store.Store{DB: db, TenantID: tenant}}
	w := httptest.NewRecorder()
	api.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	body := w.Body.String()
	for _, want := range []string{
		"# TYPE network_observer_inbox_rejected_records_total counter",
		`network_observer_inbox_rejected_records_total{code="CLOCK_INVALID",observer="site"} 101`,
		"network_observer_health_read_success 1",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("scrape lacks %q:\n%s", want, body)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
