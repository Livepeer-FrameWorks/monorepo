package control

import (
	"crypto/sha256"
	"errors"
	"net/netip"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	"google.golang.org/protobuf/proto"
)

func relayAuthorityRows(t *testing.T, tenantID, sourceOwner string) *sqlmock.Rows {
	t.Helper()
	payload, err := proto.Marshal(&mediaauthoritypb.TenantAuthority{
		TenantId: tenantID, Lifecycle: mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE,
		EffectiveClusterGrants: []*mediaauthoritypb.TenantClusterGrant{
			relayTestGrant("source-cluster", sourceOwner, "tenant_private", ""),
			relayTestGrant("dest-cluster", "owner", "tenant_private", ""),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(payload)
	return sqlmock.NewRows([]string{"payload", "payload_sha256", "refresh_after", "valid_until", "authority_version", "local_source_ready"}).
		AddRow(payload, digest[:], time.Now().Add(time.Hour), time.Now().Add(2*time.Hour), 1, true)
}

// Helmsman keeps its last answer only while it gets none. A read that fails
// says nothing about the recording or its owners, so it gets no answer.
func TestDVRSourceRequestAfterAFailedRead(t *testing.T) {
	const tenant = "10000000-0000-0000-0000-000000000001"
	failed := errors.New("database unavailable")
	for name, test := range map[string]struct {
		recordingErr, authorityErr            error
		recordingDelay, authorityDelay        time.Duration
		noAuthority, badAuthority, slowLookup bool
		limit                                 time.Duration
		host, owner                           string
		answers                               int
		source                                string
	}{
		"reads work":                                {answers: 1, source: "dtsc://10.1.2.3:4200/live+show"},
		"name cannot be resolved":                   {host: "source.example", answers: 1, source: "dtsc://source.example:4200/live+show"},
		"recording read fails":                      {recordingErr: failed},
		"recording read takes long":                 {recordingDelay: time.Minute, limit: 20 * time.Millisecond},
		"authority read fails":                      {authorityErr: failed},
		"authority read takes long":                 {authorityDelay: time.Minute, limit: 20 * time.Millisecond},
		"time ends in the lookup of a private name": {slowLookup: true, limit: 300 * time.Millisecond, host: "source.example"},
		"time ends in the lookup for another owner": {slowLookup: true, limit: 300 * time.Millisecond, host: "source.example", owner: "other", answers: 1},
		"different owner":                           {owner: "other", answers: 1},
		"no authority":                              {noAuthority: true, answers: 1},
		"invalid authority":                         {badAuthority: true, answers: 1},
	} {
		t.Run(name, func(t *testing.T) {
			host, owner := test.host, test.owner
			if host == "" {
				host = "10.1.2.3"
			}
			if owner == "" {
				owner = "owner"
			}
			if test.limit > 0 {
				previousLimit := dvrSourceTimeout
				dvrSourceTimeout = test.limit
				t.Cleanup(func() { dvrSourceTimeout = previousLimit })
			}
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			sm.SetNodeConnectionInfo(t.Context(), "source", "http://"+host+":8080", "", "source-cluster", nil)
			sm.SetNodeInfo("source", "http://"+host+":8080", true, nil, nil, "", "", map[string]any{"DTSC": "dtsc://HOST:4200/$"})
			sm.SetNodeConnectionInfo(t.Context(), "storage", "", "", "dest-cluster", nil)
			stopLookup := make(chan struct{})
			t.Cleanup(SetupTestRelayAddresses(nil, func(string) ([]netip.Addr, error) {
				if test.slowLookup {
					<-stopLookup
				}
				return nil, errors.New("lookup stopped")
			}))
			t.Cleanup(func() { close(stopLookup) })
			authorityDB, authority, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { authorityDB.Close() })
			t.Cleanup(SetupTestRelayAuthorityDB(authorityDB))
			authorityTenant := tenant
			if test.badAuthority {
				authorityTenant = "another-tenant"
			}
			rows := relayAuthorityRows(t, authorityTenant, owner)
			if test.noAuthority {
				rows = sqlmock.NewRows([]string{"payload", "payload_sha256", "refresh_after", "valid_until", "authority_version", "local_source_ready"})
			}
			authorityRead := authority.ExpectQuery("GetLocalTenantSourceAuthority").WillDelayFor(test.authorityDelay)
			if test.authorityErr != nil {
				authorityRead.WillReturnError(test.authorityErr)
			} else {
				authorityRead.WillReturnRows(rows)
			}
			recordingDB, recording, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			previous := db
			db = recordingDB
			t.Cleanup(func() { db = previous; recordingDB.Close() })
			recordingRead := recording.ExpectQuery("GetRecordingSource").WillDelayFor(test.recordingDelay)
			if test.recordingErr != nil {
				recordingRead.WillReturnError(test.recordingErr)
			} else {
				recordingRead.WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "node_id", "source_node_id", "source_runtime_name", "previous_source_runtime_name"}).
					AddRow(tenant, "storage", "source", "live+show", ""))
			}

			stream := &dvrSourceStream{}
			processDVRSourceRequest(&ipcpb.DVRSourceRequest{RequestId: "request", SourceRuntimeName: "live+show", DvrHash: "recording"},
				"storage", stream, logging.NewLogger())
			if len(stream.sent) != test.answers {
				t.Fatalf("sent %d answers (%v), want %d", len(stream.sent), stream.sent, test.answers)
			}
			if test.answers == 1 && stream.sent[0].GetDvrSourceResponse().GetSourceUrl() != test.source {
				t.Errorf("source = %q, want %q", stream.sent[0].GetDvrSourceResponse().GetSourceUrl(), test.source)
			}
			if test.authorityErr != nil {
				authority.ExpectQuery("GetLocalTenantSourceAuthority").WillReturnError(test.authorityErr)
				if decision := DecideRelay(t.Context(), tenant, LocalRelaySource("source"), "storage"); decision.PrivateAllowed {
					t.Error("a failed read allowed private addresses")
				}
			}
		})
	}
}
