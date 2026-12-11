package control

import (
	"context"
	"testing"
	"time"

	"frameworks/api_balancing/internal/appconfig"
	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/streamident"
)

const localPullStream = "60546679b497415db2338cd5cae54992"

// localPullFixture registers a source node and a storage node in two clusters
// of one tenant, with a stream registry whose publisher runs on the source.
func localPullFixture(t *testing.T) *StreamRegistry {
	t.Helper()
	useFoghornConfig(t, &appconfig.Foghorn{BalancerCapabilitySecret: "local-source-pull-secret"})
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeConnectionInfo(t.Context(), "source", "http://10.1.2.3:8080", "", "source-cluster", nil)
	sm.SetNodeInfo("source", "http://10.1.2.3:8080", true, nil, nil, "", "", map[string]any{"DTSC": "dtsc://HOST:4200/$"})
	for _, node := range []string{"storage", "relay-edge"} {
		sm.SetNodeConnectionInfo(t.Context(), node, "", "", "dest-cluster", nil)
	}
	t.Cleanup(SetupTestRelayAddresses(func(tenantID string) *mediaauthoritypb.TenantAuthority {
		if tenantID != "tenant-1" {
			return nil
		}
		return &mediaauthoritypb.TenantAuthority{EffectiveClusterGrants: []*mediaauthoritypb.TenantClusterGrant{
			relayTestGrant("source-cluster", "owner", "tenant_private", ""),
			relayTestGrant("dest-cluster", "owner", "tenant_private", ""),
		}}
	}, nil))
	pushed := nativeResp()
	pushed.IngestMode = "push"
	r := NewStreamRegistry(&fakeCommodore{resp: pushed}, "cluster-A", time.Minute)
	if _, err := r.ResolveSourceByInternalName(context.Background(), localPullStream); err != nil {
		t.Fatalf("hydrate: %v", err)
	}
	previous := StreamRegistryInstance
	SetStreamRegistry(r)
	t.Cleanup(func() { SetStreamRegistry(previous) })
	return r
}

func expectRecordingSource(t *testing.T, runtime string) {
	t.Helper()
	previous := db
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	db = database
	t.Cleanup(func() { db = previous; database.Close() })
	mock.ExpectQuery("GetRecordingSource").WithArgs("recording").WillReturnRows(
		sqlmock.NewRows([]string{"tenant_id", "node_id", "source_node_id", "source_runtime_name", "previous_source_runtime_name"}).
			AddRow("tenant-1", "storage", "source", runtime, ""))
}

func askRecordingSource(t *testing.T, runtime string) string {
	t.Helper()
	stream := &dvrSourceStream{}
	processDVRSourceRequest(&ipcpb.DVRSourceRequest{RequestId: "request", SourceRuntimeName: runtime, DvrHash: "recording"},
		"storage", stream, logging.NewLogger())
	if len(stream.sent) != 1 {
		t.Fatalf("answers = %v, want one", stream.sent)
	}
	return stream.sent[0].GetDvrSourceResponse().GetSourceUrl()
}

// The node that writes a recording pulls the live stream from its source node.
// That pull carries the source credential of exactly this destination, so the
// source admits it as the writer's pull instead of evaluating it as a viewer
// (which a token-protected stream refuses).
func TestRecordingSourcePullIsAdmittedAsThatPull(t *testing.T) {
	r := localPullFixture(t)
	projectSourceForTest(t, r, localPullStream, "source", 100, "trigger-1", "gen-1", 1)
	runtime := "live+" + localPullStream
	expectRecordingSource(t, runtime)

	sourceURL := askRecordingSource(t, runtime)
	if SourcePullBaseURL(sourceURL) != "dtsc://10.1.2.3:4200/"+runtime {
		t.Fatalf("source = %q, want the source node's address", sourceURL)
	}
	credential := SourcePullCredential(sourceURL)
	if credential == "" {
		t.Fatalf("recording source %q carries no source credential", sourceURL)
	}
	now := time.Now().Add(time.Millisecond)
	pull, ok := r.AcceptedOutboundPull(t.Context(), runtime, "source", credential, now)
	if !ok || pull.DestNodeID != "storage" || pull.DestClusterID != "dest-cluster" {
		t.Fatalf("source node admitted %+v ok=%v, want the storage node's pull", pull, ok)
	}
	if _, ok := r.AcceptedOutboundPull(t.Context(), runtime, "storage", credential, now); ok {
		t.Fatal("the credential was admitted on a node that is not the source")
	}
	projectSourceForTest(t, r, localPullStream, "source", 101, "trigger-2", "gen-2", 2)
	if _, ok := r.AcceptedOutboundPull(t.Context(), runtime, "source", credential, now); ok {
		t.Fatal("the credential outlived the publisher generation it was issued for")
	}
}

// A runtime name that is not the current source's (a handoff's previous
// runtime, or no source at all) gets the address without a credential, which
// the source then evaluates as a viewer, as before.
func TestRecordingSourceWithoutCurrentSourceHasNoCredential(t *testing.T) {
	r := localPullFixture(t)
	runtime := "live+" + localPullStream
	expectRecordingSource(t, runtime)
	if got := askRecordingSource(t, runtime); got != "dtsc://10.1.2.3:4200/"+runtime {
		t.Fatalf("source without a publisher = %q, want the plain address", got)
	}
	projectSourceForTest(t, r, localPullStream, "relay-edge", 100, "trigger-1", "gen-1", 1)
	if got, ok := LocalSourcePullURL(t.Context(), "tenant-1", runtime, "source", "storage", "dtsc://source:4200/"+runtime); ok || got != "dtsc://source:4200/"+runtime {
		t.Fatalf("pull from a node that is not the publisher = %q ok=%v", got, ok)
	}
	if _, ok := LocalSourcePullURL(t.Context(), "another-tenant", runtime, "relay-edge", "storage", "dtsc://relay-edge:4200/"+runtime); ok {
		t.Fatal("another tenant's lookup bound a pull of this stream")
	}
}

// A configured source (pull or Mist-native ingest) has no publisher
// generation; its pull is bound as a configured pull of the named node.
func TestLocalSourcePullOfAConfiguredSource(t *testing.T) {
	localPullFixture(t)
	r := newPopulatedRegistry(t)
	SetStreamRegistry(r)
	raw := "dtsc://source:4200/" + localPullStream
	got, ok := LocalSourcePullURL(t.Context(), "tenant-1", localPullStream, "source", "storage", raw)
	if !ok {
		t.Fatalf("configured source pull = %q, want a credential", got)
	}
	now := time.Now().Add(time.Millisecond)
	if pull, admitted := r.AcceptedOutboundPull(t.Context(), localPullStream, "source", SourcePullCredential(got), now); !admitted || !pull.ConfiguredSource {
		t.Fatalf("configured pull admitted=%v pull=%+v", admitted, pull)
	}
	if _, admitted := r.AcceptedOutboundPull(t.Context(), localPullStream, "relay-edge", SourcePullCredential(got), now); admitted {
		t.Fatal("the configured pull's credential was admitted on another node")
	}
}

// A publisher bound to its own runtime name is recorded with that name on both
// sides; the writer of a recording runs the same name. Another runtime name
// gets no credential.
func TestLocalSourcePullKeepsThePublisherRuntime(t *testing.T) {
	r := localPullFixture(t)
	const generation = "84ed1d31-13d2-468d-b7b5-ef132d4e3ee9"
	runtime, err := streamident.BoundRuntimeName(localPullStream, streamident.RuntimePublisher, generation)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, applied, projectErr := r.projectSourceWithPriorGenerationContext(t.Context(), localPullStream, "source", 100, "trigger-1", generation, 1,
		PublisherRuntimeBinding{RuntimeName: runtime, LayoutVersion: 1, LeaseEpoch: 3, TenantID: "tenant-1"}); projectErr != nil || !applied {
		t.Fatalf("project bound publisher: applied=%v err=%v", applied, projectErr)
	}
	raw := "dtsc://source:4200/" + runtime
	got, ok := LocalSourcePullURL(t.Context(), "tenant-1", runtime, "source", "storage", raw)
	if !ok || SourcePullCredential(got) == "" || SourcePullBaseURL(got) != raw {
		t.Fatalf("bound publisher pull = %q ok=%v, want the URL with a credential", got, ok)
	}
	entry, _, _ := r.currentSourceEntry(t.Context(), localPullStream)
	loc, _ := entry.LocalLocation(r.clusterID)
	if len(loc.OutboundPullers) != 1 || loc.OutboundPullers[0].SourceRuntimeName != runtime ||
		loc.OutboundPullers[0].DestRuntimeName != runtime || loc.OutboundPullers[0].SourceLeaseEpoch != 3 {
		t.Fatalf("recorded pulls = %+v", loc.OutboundPullers)
	}
	if _, ok := LocalSourcePullURL(t.Context(), "tenant-1", "live+"+localPullStream, "source", "relay-edge", "dtsc://source:4200/live+"+localPullStream); ok {
		t.Fatal("a pull of another runtime name was bound to the publisher")
	}
}

// A relay prepared for a destination owns that destination's record. A pull
// that keeps the source's name never replaces it, as that would fence the
// relay's handoff and void the credential it presents.
func TestLocalSourcePullNeverReplacesARelay(t *testing.T) {
	r := localPullFixture(t)
	projectSourceForTest(t, r, localPullStream, "source", 100, "trigger-1", "gen-1", 1)
	relay, err := r.RecordOutboundPull(context.Background(), localPullStream, OutboundPull{TenantID: "tenant-1",
		SourceMediaClusterID: "source-cluster", SourceNodeID: "source", SourceGeneration: "gen-1", SourceRevision: 1,
		DestClusterID: "dest-cluster", DestNodeID: "storage", DTSCURL: "dtsc://source:4200/relay"})
	if err != nil {
		t.Fatal(err)
	}
	runtime := "live+" + localPullStream
	if got, ok := LocalSourcePullURL(t.Context(), "tenant-1", runtime, "source", "storage", "dtsc://source:4200/"+runtime); ok || SourcePullCredential(got) != "" {
		t.Fatalf("pull over a relay's record = %q ok=%v", got, ok)
	}
	relayURL, err := SourcePullURL(relay.DTSCURL, localPullStream, relay)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r.AcceptedOutboundPull(t.Context(), runtime, "source", SourcePullCredential(relayURL), time.Now().Add(time.Millisecond)); !ok {
		t.Fatal("the relay's credential stopped being admitted")
	}
}
