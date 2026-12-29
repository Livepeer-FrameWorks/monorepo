//go:build schema_verify

package main

import (
	"context"
	"errors"
	"testing"

	"frameworks/api_webhooks/internal/appconfig"
	"frameworks/api_webhooks/internal/grpcserver"
	"frameworks/api_webhooks/internal/ledger"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate/tenantstatetest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
	"github.com/prometheus/client_golang/prometheus"
)

type plainCipher struct{}

func (plainCipher) Encrypt(value string) (string, error) { return value, nil }
func (plainCipher) Decrypt(value string) (string, error) { return value, nil }

type noTester struct{}

func (noTester) SendTest(context.Context, ledger.Endpoint) (ledger.Delivery, ledger.Attempt, error) {
	return ledger.Delivery{}, ledger.Attempt{}, errors.New("no test delivery")
}

func TestBosunMalformedIDsStayOutOfPostgres_RealPG(t *testing.T) {
	rejected := &methodaccess.RejectedValues{}
	db := rejected.Open(t, "bosun")
	server, err := newGRPCServer(t.Context(), &appconfig.Bosun{
		ServiceToken: methodaccess.ServiceToken(), JWTSecret: string(methodaccess.JWTSecret()), MetadataPolicy: "allow", AllowInsecure: true,
	}, logging.NewLogger(), db, &grpcserver.Server{Store: &ledger.Store{DB: db, Cipher: plainCipher{}}, Tenants: new(tenantstatetest.Reader).Guard(), Tester: noTester{}, Logger: logging.NewLogger()},
		prometheus.NewCounterVec(prometheus.CounterOpts{Name: "requests"}, []string{"method", "status"}), prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "duration"}, []string{"method"}),
		methodaccess.ValidateSession, nil)
	if err != nil {
		t.Fatal(err)
	}
	methodaccess.RunMalformedIDs(t, methodaccess.MalformedIDs{Server: server, Rejected: rejected})
}
