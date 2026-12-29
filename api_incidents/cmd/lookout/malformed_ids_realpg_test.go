//go:build schema_verify

package main

import (
	"testing"

	"frameworks/api_incidents/internal/appconfig"
	"frameworks/api_incidents/internal/grpcserver"
	"frameworks/api_incidents/internal/incidents"
	"frameworks/api_incidents/internal/platformissues"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
	"github.com/prometheus/client_golang/prometheus"
)

func TestLookoutMalformedIDsStayOutOfPostgres_RealPG(t *testing.T) {
	rejected := &methodaccess.RejectedValues{}
	db := rejected.Open(t, "lookout")
	server, err := newGRPCServer(t.Context(), &appconfig.Lookout{
		ServiceToken: methodaccess.ServiceToken(), JWTSecret: string(methodaccess.JWTSecret()), MetadataPolicy: "allow", AllowInsecure: true,
	}, logging.NewLogger(), db, &grpcserver.Server{Incidents: &incidents.Service{DB: db, Logger: logging.NewLogger()}, Logger: logging.NewLogger(), PlatformIssues: &platformissues.Service{DB: db, TenantID: methodaccess.TenantA, Settings: func() platformissues.Settings { return platformissues.Settings{} }}},
		prometheus.NewCounterVec(prometheus.CounterOpts{Name: "requests"}, []string{"method", "status"}), prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "duration"}, []string{"method"}),
		methodaccess.ValidateSession, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	methodaccess.RunMalformedIDs(t, methodaccess.MalformedIDs{Server: server, Rejected: rejected})
}
