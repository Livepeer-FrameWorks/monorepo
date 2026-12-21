package delivery

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_webhooks/internal/ledger"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate/tenantstatetest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/webhooksig"

	"github.com/DATA-DOG/go-sqlmock"
)

type plainCipher struct{}

func (plainCipher) Encrypt(s string) (string, error) { return s, nil }
func (plainCipher) Decrypt(s string) (string, error) { return s, nil }

// Between the claim and the send, the tenant can disable, delete, or repoint
// the endpoint, and another worker can take over an expired lease. A request
// then goes to the current URL or is not made.
func TestProcessSendsOnlyALiveClaimToTheCurrentURL(t *testing.T) {
	var oldHits, newHits atomic.Int32
	receiver := func(hits *atomic.Int32) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	oldURL, newURL := receiver(&oldHits), receiver(&newHits)
	key, err := webhooksig.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		rows     *sqlmock.Rows
		old, new int32
	}{
		{"claim ended", sqlmock.NewRows([]string{"url"}), 0, 0},
		{"url changed", sqlmock.NewRows([]string{"url"}).AddRow(newURL.URL), 0, 1},
		{"unchanged", sqlmock.NewRows([]string{"url"}).AddRow(oldURL.URL), 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldHits.Store(0)
			newHits.Store(0)
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectQuery("SELECT secret_ciphertext").WillReturnRows(sqlmock.NewRows([]string{"secret_ciphertext"}).AddRow(key.String()))
			mock.ExpectQuery("SELECT e.url").WithArgs("tenant", "delivery", "token").WillReturnRows(tc.rows)
			// The settlement is not under test; it fails on the next query.
			w := &Worker{Store: &ledger.Store{DB: db, Cipher: plainCipher{}}, Tenants: new(tenantstatetest.Reader).Guard(), Sender: &Sender{HTTP: http.DefaultClient}}
			w.Process(ledger.Claim{DeliveryID: "delivery", TenantID: "tenant", EndpointID: "endpoint", EndpointURL: oldURL.URL,
				APIVersion: "v1", LeaseToken: "token", Event: storedClipReady(t)}, time.Now().Add(ledger.Lease))
			if oldHits.Load() != tc.old || newHits.Load() != tc.new {
				t.Fatalf("requests to the claimed URL = %d, to the current one = %d; want %d and %d", oldHits.Load(), newHits.Load(), tc.old, tc.new)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
