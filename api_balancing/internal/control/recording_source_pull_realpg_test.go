//go:build schema_verify

package control

import (
	"testing"
	"time"

	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
)

// The writer of an active recording asks where to read its source. The
// answer, read from the recording's stored start, carries the credential of
// the writer's own pull, and only the source node admits it, only for the
// publisher generation it was issued for.
func TestRecordingSourcePullCredential_RealPG(t *testing.T) {
	r := localPullFixture(t)
	conn := startRealPG(t)
	previous := db
	db = conn
	t.Cleanup(func() { db = previous })
	runtime := "live+" + localPullStream
	if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.artifacts
		(artifact_hash, artifact_type, tenant_id, internal_name, status, dvr_start_dispatch)
		VALUES ('recording', 'dvr', 'aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa', $1, 'recording',
		        jsonb_build_object('state', 'sent', 'node_id', 'storage', 'source_node_id', 'source', 'source_runtime_name', $2::text))`,
		localPullStream, runtime); err != nil {
		t.Fatal(err)
	}
	// The registry entry and the recording name the same tenant.
	r.UpsertLocalSource(StreamEntry{InternalName: localPullStream, TenantID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"})
	t.Cleanup(SetupTestRelayAddresses(func(string) *mediaauthoritypb.TenantAuthority {
		return &mediaauthoritypb.TenantAuthority{EffectiveClusterGrants: []*mediaauthoritypb.TenantClusterGrant{
			relayTestGrant("source-cluster", "owner", "tenant_private", ""),
			relayTestGrant("dest-cluster", "owner", "tenant_private", ""),
		}}
	}, nil))

	if got := askRecordingSource(t, runtime); SourcePullCredential(got) != "" {
		t.Fatalf("source %q carries a credential while no publisher runs", got)
	}
	projectSourceForTest(t, r, localPullStream, "source", 100, "trigger-1", "gen-1", 1)
	sourceURL := askRecordingSource(t, runtime)
	credential := SourcePullCredential(sourceURL)
	if credential == "" {
		t.Fatalf("recording source %q carries no source credential", sourceURL)
	}
	now := time.Now().Add(time.Millisecond)
	if pull, ok := r.AcceptedOutboundPull(t.Context(), runtime, "source", credential, now); !ok || pull.DestNodeID != "storage" {
		t.Fatalf("source admitted %+v ok=%v, want the writer's pull", pull, ok)
	}
	if _, ok := r.AcceptedOutboundPull(t.Context(), runtime, "relay-edge", credential, now); ok {
		t.Fatal("another node admitted the writer's credential")
	}
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.artifacts SET status = 'completed' WHERE artifact_hash = 'recording'`); err != nil {
		t.Fatal(err)
	}
	if got := askRecordingSource(t, runtime); got != "" {
		t.Fatalf("ended recording got source %q", got)
	}
}
