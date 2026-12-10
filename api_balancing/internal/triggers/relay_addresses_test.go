package triggers

import (
	"errors"
	"net/netip"
	"testing"
	"time"

	"frameworks/api_balancing/internal/appconfig"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
)

// Address decisions in these tests do not use a real resolver: every name has a
// public address, unless a test sets its own lookup.
func init() {
	control.SetupTestRelayAddresses(nil, func(string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("9.9.9.9")}, nil
	})
}

func relayTestAuthority(sourceOwner, destOwner string) func(string) *mediaauthoritypb.TenantAuthority {
	return func(string) *mediaauthoritypb.TenantAuthority {
		return &mediaauthoritypb.TenantAuthority{EffectiveClusterGrants: []*mediaauthoritypb.TenantClusterGrant{
			{ClusterId: "media-origin", OwnerTenantId: sourceOwner, ClusterClass: "tenant_private", ControlCellId: "cluster-origin"},
			{ClusterId: "cluster-local", OwnerTenantId: destOwner, ClusterClass: "tenant_private", ControlCellId: "cluster-local"},
		}}
	}
}

func relayTestLookup(addresses ...string) func(string) ([]netip.Addr, error) {
	return func(string) ([]netip.Addr, error) {
		var found []netip.Addr
		for _, address := range addresses {
			found = append(found, netip.MustParseAddr(address))
		}
		if len(found) == 0 {
			return nil, errors.New("lookup failed")
		}
		return found, nil
	}
}

func TestStreamSourceChecksRecordedPullAddress(t *testing.T) {
	const offline = control.OfflineUnavailable
	for name, test := range map[string]struct {
		host        string
		lookup      []string
		sourceOwner string
		want        string
		wantBare    string // when it differs for a stream without a prefix
	}{
		"same owner, private address":           {"10.1.2.3", nil, "owner", "10.1.2.3", ""},
		"same owner, private name":              {"origin", []string{"10.1.2.3"}, "owner", "origin", "10.1.2.3"},
		"different owner, private address":      {"10.1.2.3", nil, "other", offline, ""},
		"unknown owner, private address":        {"10.1.2.3", nil, "", offline, ""},
		"different owner, loopback":             {"127.0.0.1", nil, "other", offline, ""},
		"same owner, loopback":                  {"127.0.0.1", nil, "owner", offline, ""},
		"different owner, private name":         {"origin", []string{"10.1.2.3"}, "other", offline, ""},
		"different owner, mixed answers":        {"origin", []string{"10.1.2.3", "9.9.9.9"}, "other", "9.9.9.9", ""},
		"different owner, public name":          {"origin", []string{"9.9.9.9"}, "other", "9.9.9.9", ""},
		"different owner, failed lookup":        {"origin", nil, "other", offline, ""},
		"different owner, variable in the host": {"$host", []string{"9.9.9.9"}, "other", offline, ""},
	} {
		t.Run(name, func(t *testing.T) {
			for _, stream := range []string{"live+show", "pull+show", "show"} {
				t.Cleanup(control.SetupTestRelayAddresses(relayTestAuthority(test.sourceOwner, "owner"), relayTestLookup(test.lookup...)))
				processor := newTestProcessor(t)
				tail := ":4200/" + stream + "?token=fwsrc.attempt.mac"
				seedPreparedOriginPull(t, processor, stream, "edge", "dtsc://"+test.host+tail)
				got, _, err := processor.handleStreamSource(&ipcpb.MistTrigger{NodeId: "edge", TriggerPayload: &ipcpb.MistTrigger_StreamSource{
					StreamSource: &ipcpb.StreamSourceTrigger{StreamName: stream},
				}})
				want := test.want
				if stream == "show" && test.wantBare != "" {
					want = test.wantBare
				}
				if want != offline {
					want = "dtsc://" + want + tail
				}
				if err != nil || got != want {
					t.Errorf("%s = %q, %v; want %q", stream, got, err, want)
				}
			}
		})
	}
}

// The decision belongs to each reply, so a new owner applies to a recorded pull.
func TestStreamSourceDecidesAgainForRecordedPull(t *testing.T) {
	processor := newTestProcessor(t)
	seedPreparedOriginPull(t, processor, "live+show", "edge", "dtsc://10.1.2.3:4200/live+show")
	for _, test := range []struct{ owner, want string }{
		{"owner", "dtsc://10.1.2.3:4200/live+show"}, {"other", control.OfflineUnavailable},
	} {
		restore := control.SetupTestRelayAddresses(relayTestAuthority(test.owner, "owner"), relayTestLookup())
		got, _, err := processor.handleStreamSource(&ipcpb.MistTrigger{NodeId: "edge", TriggerPayload: &ipcpb.MistTrigger_StreamSource{
			StreamSource: &ipcpb.StreamSourceTrigger{StreamName: "live+show"},
		}})
		restore()
		if err != nil || got != test.want {
			t.Errorf("with source owner %s: %q, %v; want %q", test.owner, got, err, test.want)
		}
	}
}

func TestLocalDVRSourcePullChecksAddress(t *testing.T) {
	useFoghornConfig(t, &appconfig.Foghorn{BalancerCapabilitySecret: "dvr-source-test-secret"})
	for owner, allowed := range map[string]bool{"owner": true, "other": false, "": false} {
		t.Run("source owner "+owner, func(t *testing.T) {
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			sm.SetNodeConnectionInfo(t.Context(), "origin", "http://10.1.2.3:8080", "", "media-origin", nil)
			sm.SetNodeConnectionInfo(t.Context(), "viewer-edge", "", "", "cluster-local", nil)
			sm.SetNodeInfo("origin", "http://10.1.2.3:8080", true, nil, nil, "", "", map[string]any{"DTSC": "dtsc://HOST:4200/$"})
			previousDB, previousRegistry := control.GetDB(), control.StreamRegistryInstance
			database, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			control.SetDB(database)
			control.SetStreamRegistry(control.NewStreamRegistry(nil, "cell", time.Minute))
			t.Cleanup(func() {
				control.SetDB(previousDB)
				control.SetStreamRegistry(previousRegistry)
				database.Close()
			})
			mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
			t.Cleanup(control.SetupTestRelayAddresses(relayTestAuthority(owner, "owner"), relayTestLookup()))
			got := newTestProcessor(t).localDVRSourcePull(t.Context(), "dvr+recording",
				&control.DVRArtifactDispatch{TenantID: "tenant", InternalName: "recording", RecordingNode: "origin",
					ClusterPeers: []*clusterpeerpb.TenantClusterPeer{{ClusterId: "cluster-local"}}}, "viewer-edge")
			if (got != "") != allowed {
				t.Errorf("source = %q, want one: %v", control.SourcePullBaseURL(got), allowed)
			}
		})
	}
}
