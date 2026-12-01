package jobs

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/netip"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	"google.golang.org/protobuf/proto"
)

// Address decisions in these tests do not use a real resolver: every name has a
// public address, unless a test sets its own lookup.
func init() {
	control.SetupTestRelayAddresses(nil, func(string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("9.9.9.9")}, nil
	})
}

func relayTestAuthority(sourceOwner string) func(string) *mediaauthoritypb.TenantAuthority {
	return func(string) *mediaauthoritypb.TenantAuthority {
		return &mediaauthoritypb.TenantAuthority{EffectiveClusterGrants: []*mediaauthoritypb.TenantClusterGrant{
			{ClusterId: "source-cluster", OwnerTenantId: sourceOwner, ClusterClass: "tenant_private"},
			{ClusterId: "dest-cluster", OwnerTenantId: "owner", ClusterClass: "tenant_private"},
		}}
	}
}

// The stored start keeps the source's own URL, so each send decides again.
func TestDVRStartingRecoveryChecksSourceAddress(t *testing.T) {
	const tail = ":4200/live+stream1"
	for name, test := range map[string]struct{ host, owner, want string }{
		"same owner, private address":      {"10.1.2.3", "owner", "10.1.2.3"},
		"different owner, private address": {"10.1.2.3", "other", ""},
		"unknown owner, private address":   {"10.1.2.3", "", ""},
		"different owner, public name":     {"node-1", "other", "9.9.9.9"},
		"same owner, name":                 {"node-1", "owner", "9.9.9.9"},
	} {
		t.Run(name, func(t *testing.T) {
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			sm.SetNodeConnectionInfo(t.Context(), "source-1", "", "", "source-cluster", nil)
			sm.SetNodeConnectionInfo(t.Context(), "node-1", "", "", "dest-cluster", nil)
			t.Cleanup(control.SetupTestRelayAddresses(relayTestAuthority(test.owner), func(string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("9.9.9.9")}, nil
			}))
			j, mock, cleanup := newDVRRecoveryJob(t)
			defer cleanup()
			seams := &dvrRecoverySeams{}
			seams.wire(j)
			var sent []string
			j.sendStart = func(_ string, req *ipcpb.DVRStartRequest) error {
				sent = append(sent, req.GetSourceBaseUrl())
				return nil
			}
			mock.ExpectQuery(`FROM foghorn\.artifacts a`).WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "tenant_id", "status", "dvr_start_dispatch"}).
				AddRow("dvr-1", "t1", "starting", dvrSourceTestDispatch(t, "dtsc://"+test.host+tail)))
			j.reconcile()
			want := []string{"dtsc://" + test.want + tail}
			if test.want == "" {
				want = nil
			}
			if len(sent) != len(want) || (len(sent) == 1 && sent[0] != want[0]) {
				t.Fatalf("sent sources %q, want %q", sent, want)
			}
		})
	}
}

func dvrSourceTestDispatch(t *testing.T, source string) string {
	t.Helper()
	encoded, err := json.Marshal(DVRStartDispatch{
		State: DVRDispatchStatePending, NodeID: "node-1", NodeBaseURL: "http://node-1", SourceRuntimeName: "live+stream1",
		SourceBaseURL: source, SourceNodeID: "source-1", InternalName: "stream1", DispatchedAt: time.Now().Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func relayAuthorityRows(t *testing.T, tenantID string) *sqlmock.Rows {
	t.Helper()
	authority := relayTestAuthority("owner")(tenantID)
	authority.TenantId = tenantID
	authority.Lifecycle = mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE
	payload, err := proto.Marshal(authority)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(payload)
	return sqlmock.NewRows([]string{"payload", "payload_sha256", "refresh_after", "valid_until", "authority_version", "local_source_ready"}).
		AddRow(payload, digest[:], time.Now().Add(time.Hour), time.Now().Add(2*time.Hour), 1, true)
}

// A failed read is no decision. Nothing is sent, also not to a public address,
// and the start stays pending.
func TestDVRStartingRecoveryWaitsForAuthority(t *testing.T) {
	for _, host := range []string{"10.1.2.3", "9.9.9.9"} {
		t.Run(host, func(t *testing.T) {
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			sm.SetNodeConnectionInfo(t.Context(), "source-1", "", "", "source-cluster", nil)
			sm.SetNodeConnectionInfo(t.Context(), "node-1", "", "", "dest-cluster", nil)
			authorityDB, authority, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { authorityDB.Close() })
			t.Cleanup(control.SetupTestRelayAuthorityDB(authorityDB))
			authority.ExpectQuery("GetLocalTenantSourceAuthority").WillReturnError(errors.New("database unavailable"))
			authority.ExpectQuery("GetLocalTenantSourceAuthority").WillReturnRows(relayAuthorityRows(t, "t1"))
			j, mock, cleanup := newDVRRecoveryJob(t)
			defer cleanup()
			seams := &dvrRecoverySeams{}
			seams.wire(j)
			var sent []string
			j.sendStart = func(_ string, req *ipcpb.DVRStartRequest) error {
				sent = append(sent, req.GetSourceBaseUrl())
				return nil
			}
			source := "dtsc://" + host + ":4200/live+stream1"
			for attempt, want := range []int{0, 1} {
				mock.ExpectQuery(`FROM foghorn\.artifacts a`).WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "tenant_id", "status", "dvr_start_dispatch"}).
					AddRow("dvr-1", "t1", "starting", dvrSourceTestDispatch(t, source)))
				j.reconcile()
				if len(sent) != want || seams.stopCalls != 0 || seams.finalizeCalls != 0 {
					t.Fatalf("attempt %d: sent %q with %d stops and %d finalized, want %d starts only", attempt, sent, seams.stopCalls, seams.finalizeCalls, want)
				}
			}
			if sent[0] != source {
				t.Fatalf("sent %q, want %q", sent[0], source)
			}
		})
	}
}
