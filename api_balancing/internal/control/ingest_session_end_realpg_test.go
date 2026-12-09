//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	publicv1 "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/events/public/v1"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

// sessionEndEffect is the offline effect queued for one ended ingest session.
type sessionEndEffect struct {
	id                                      int64
	setNodeOffline, teardown, broadcast     bool
	drain, decklogDone                      bool
	end                                     *ipcpb.MistTrigger
	sessionEndedAtMillis, sessionStartedAt  int64
	sessionNode, sessionCluster, sessionRef string
}

func readSessionEndEffect(t *testing.T, tenantID, generation string) (sessionEndEffect, bool) {
	t.Helper()
	var got sessionEndEffect
	var trigger []byte
	err := db.QueryRowContext(context.Background(), `
		SELECT e.id, e.set_node_offline, e.teardown_stream, e.broadcast_offline, e.drain_publisher, e.decklog_done, e.decklog_trigger,
		       COALESCE(s.ended_at_unix_millis, 0), s.node_id, COALESCE(s.ingest_cluster_id, ''), COALESCE(s.stream_id::text, '')
		  FROM foghorn.ingest_offline_effects e
		  JOIN foghorn.ingest_sessions s ON s.tenant_id=e.tenant_id AND s.id=e.source_generation
		 WHERE e.tenant_id=$1::uuid AND e.source_generation=$2::uuid`, tenantID, generation).Scan(
		&got.id, &got.setNodeOffline, &got.teardown, &got.broadcast, &got.drain, &got.decklogDone, &trigger,
		&got.sessionEndedAtMillis, &got.sessionNode, &got.sessionCluster, &got.sessionRef)
	if errors.Is(err, sql.ErrNoRows) {
		return got, false
	}
	if err != nil {
		t.Fatalf("read offline effect of %s: %v", generation, err)
	}
	if len(trigger) > 0 {
		got.end = &ipcpb.MistTrigger{}
		if err := proto.Unmarshal(trigger, got.end); err != nil {
			t.Fatalf("decode offline effect Decklog trigger: %v", err)
		}
	}
	return got, true
}

// assertSessionEnd checks that effect carries the stream_end of generation under the id a Mist
// STREAM_END for that session resolves, so Periscope keeps one end for it.
func assertSessionEnd(t *testing.T, effect sessionEndEffect, tenantID, internalName, generation, reason string) {
	t.Helper()
	end := effect.end
	if end == nil || end.GetStreamEnd() == nil {
		t.Fatalf("offline effect of %s carries no STREAM_END", generation)
	}
	if effect.decklogDone {
		t.Fatalf("offline effect of %s marks its STREAM_END forwarded before any dispatch", generation)
	}
	if want := SessionEndEventID(generation); end.GetEventId() != want || end.GetRequestId() != want {
		t.Fatalf("session end id = %q/%q, want %q", end.GetEventId(), end.GetRequestId(), want)
	}
	se := end.GetStreamEnd()
	if !se.GetInferred() || se.GetEndedReason() != reason || !IsPlatformEndedStreamEnd(end) {
		t.Fatalf("session end = %+v, want an inferred end with reason %q", end, reason)
	}
	if end.GetTenantId() != tenantID || end.GetNodeId() != effect.sessionNode || se.GetStreamName() != "live+"+internalName ||
		se.GetStreamId() != effect.sessionRef || end.GetStreamId() != effect.sessionRef || end.GetClusterId() != effect.sessionCluster {
		t.Fatalf("session end identity = %+v, want tenant %s node %s stream %s cluster %s", end, tenantID, effect.sessionNode, effect.sessionRef, effect.sessionCluster)
	}
	if se.GetTriggerUnixMillis() != effect.sessionEndedAtMillis || end.GetTriggerUnixMillis() != effect.sessionEndedAtMillis {
		t.Fatalf("session end time = %d, want the session's ended_at_unix_millis %d", se.GetTriggerUnixMillis(), effect.sessionEndedAtMillis)
	}
}

// A publisher on a new node takes over a confirmed session whose node is gone. That node may never
// send the session's STREAM_END, so the takeover queues the session's end in an offline effect that
// owes nothing else: the new generation's projection replaces the source.
func TestTakeoverQueuesConfirmedIncumbentStreamEnd_RealPG(t *testing.T) {
	useRealPG(t)
	useConnOwnerStore(t)
	ctx := context.Background()
	const stream = "takeover-session-end"
	incumbent := mintProjected(t, "node-gone", stream, lostStreamID, 700, "u-takeover-old", 1000)
	successor, outcome, err := MintIngestSession(ctx, IngestSessionRequest{
		TenantID: domainTenant, NodeID: "node-new", InternalName: stream, StreamID: lostStreamID, PlaybackID: lostPlaybackID,
		Protocol: publicv1.IngestProtocol_INGEST_PROTOCOL_RTMP, ConnectorPID: 701, TriggerUUID: "u-takeover-new", StartedAtMillis: 2000, IngestClusterID: "cell-a",
	}, logging.NewLogger())
	if err != nil || outcome != IngestSessionActive || successor == incumbent {
		t.Fatalf("takeover: id=%q outcome=%v err=%v", successor, outcome, err)
	}
	if ended, reason := sessionEnded(t, incumbent); !ended || reason != IngestEndedSupersededByNewNode {
		t.Fatalf("incumbent after takeover: ended=%v reason=%q", ended, reason)
	}
	effect, ok := readSessionEndEffect(t, domainTenant, incumbent)
	if !ok {
		t.Fatal("takeover of a confirmed session queued no offline effect for its stream_end")
	}
	assertSessionEnd(t, effect, domainTenant, stream, incumbent, IngestEndedSupersededByNewNode)
	if effect.setNodeOffline || effect.teardown || effect.broadcast || effect.drain {
		t.Fatalf("takeover effect owes state legs %+v; the successor's projection replaces the source", effect)
	}
	if n := offlineEffectCount(t, domainTenant, stream); n != 1 {
		t.Fatalf("offline effects after takeover = %d, want 1", n)
	}
}

// The successor of a superseded session is active when the worker claims the superseded session's
// offline effect. Its state legs are superseded, but the end of a session Foghorn ended itself names
// that session: the worker still forwards it, retries it until Decklog takes it, and only then
// retires the effect.
func TestPlatformEndedStreamEndOutlivesActiveSuccessor_RealPG(t *testing.T) {
	useRealPG(t)
	useConnOwnerStore(t)
	ctx := context.Background()
	const stream = "takeover-end-dispatch"
	incumbent := mintProjected(t, "node-gone", stream, lostStreamID, 710, "u-dispatch-old", 1000)
	if _, outcome, err := MintIngestSession(ctx, IngestSessionRequest{
		TenantID: domainTenant, NodeID: "node-new", InternalName: stream, StreamID: lostStreamID, PlaybackID: lostPlaybackID,
		Protocol: publicv1.IngestProtocol_INGEST_PROTOCOL_RTMP, ConnectorPID: 711, TriggerUUID: "u-dispatch-new", StartedAtMillis: 2000, IngestClusterID: "cell-a",
	}, logging.NewLogger()); err != nil || outcome != IngestSessionActive {
		t.Fatalf("takeover: outcome=%v err=%v", outcome, err)
	}
	queued, ok := readSessionEndEffect(t, domainTenant, incumbent)
	if !ok || queued.end == nil {
		t.Fatal("takeover of a confirmed session queued no stream_end")
	}
	claim := func() OfflineEffect {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE foghorn.ingest_offline_effects SET next_attempt_at=NOW(), leased_until=NULL WHERE id=$1`, queued.id); err != nil {
			t.Fatal(err)
		}
		effects, err := ClaimOfflineEffects(ctx, 100, time.Minute, "test-instance")
		if err != nil {
			t.Fatalf("claim offline effects: %v", err)
		}
		for _, effect := range effects {
			if effect.ID == queued.id {
				return effect
			}
		}
		t.Fatalf("offline effect %d not claimable", queued.id)
		return OfflineEffect{}
	}
	var forwarded []*ipcpb.MistTrigger
	dispatch := func(fail bool) func(context.Context, OfflineEffect) (OfflineEffectLegResults, error) {
		return func(_ context.Context, effect OfflineEffect) (OfflineEffectLegResults, error) {
			legs := OfflineEffectLegResults{StateSuperseded: effect.StateSuperseded}
			end := &ipcpb.MistTrigger{}
			if err := proto.Unmarshal(effect.DecklogTrigger, end); err != nil || !IsPlatformEndedStreamEnd(end) || effect.DecklogDone || !effect.StateSuperseded {
				t.Fatalf("dispatch got %+v, want superseded state legs with the session end owed", effect)
			}
			if fail {
				return legs, errors.New("decklog unavailable")
			}
			forwarded = append(forwarded, end)
			legs.DecklogDone = true
			return legs, nil
		}
	}

	if completed, err := ApplyClaimedOfflineEffect(ctx, claim(), dispatch(true)); err == nil || completed {
		t.Fatalf("failed forward: completed=%v err=%v, want the error and no completion", completed, err)
	}
	var state string
	var decklogDone bool
	if err := db.QueryRowContext(ctx, `SELECT state, decklog_done FROM foghorn.ingest_offline_effects WHERE id=$1`, queued.id).Scan(&state, &decklogDone); err != nil {
		t.Fatal(err)
	}
	if state != "pending" || decklogDone {
		t.Fatalf("after a failed forward: state=%q decklog_done=%v, want the end still owed", state, decklogDone)
	}

	if completed, err := ApplyClaimedOfflineEffect(ctx, claim(), dispatch(false)); err != nil || !completed {
		t.Fatalf("forward: completed=%v err=%v", completed, err)
	}
	if len(forwarded) != 1 || forwarded[0].GetEventId() != SessionEndEventID(incumbent) {
		t.Fatalf("forwarded %v, want the superseded session's end once", forwarded)
	}
	if err := db.QueryRowContext(ctx, `SELECT state FROM foghorn.ingest_offline_effects WHERE id=$1`, queued.id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "superseded" {
		t.Fatalf("effect state after the end was forwarded = %q, want superseded", state)
	}
}

func publisherEndRequest(node string) IngestSessionRequest {
	return IngestSessionRequest{
		TenantID: uuid.NewString(), StreamID: uuid.NewString(), NodeID: node, InternalName: uuid.NewString(), ConnectorPID: 100,
		TriggerUUID: uuid.NewString(), StartedAtMillis: time.Now().UnixMilli(), IngestClusterID: "cell-a",
		Authority: &IngestAuthoritySnapshot{CapacityMaxStreams: 1},
	}
}

// The production admission path: prepare_publisher_admission_v1 supersedes a confirmed incumbent
// whose node is gone and queues that incumbent's stream_end, ended at the successor's start. An
// incumbent that never confirmed wrote no stream_start and gets none.
func TestPublisherAdmissionTakeoverQueuesIncumbentStreamEnd_RealPG(t *testing.T) {
	useRealPG(t)
	ctx := context.Background()
	previousGuard := ingestTakeoverNodeGuard
	ingestTakeoverNodeGuard = func(context.Context, string) (func(), error) { return func() {}, nil }
	t.Cleanup(func() { ingestTakeoverNodeGuard = previousGuard })
	repository := NewPublisherAdmissionRepository(db)
	logger := logging.NewLogger()
	takeOver := func(t *testing.T, confirmed bool) (IngestSessionRequest, string) {
		t.Helper()
		old := publisherEndRequest("node-gone-" + uuid.NewString())
		incumbent, err := repository.Prepare(ctx, old, logger)
		if err != nil || incumbent.Outcome != IngestSessionActive {
			t.Fatalf("incumbent: %+v %v", incumbent, err)
		}
		if confirmed {
			projectAged(t, incumbent.Generation, 10*time.Minute)
		}
		next := old
		next.NodeID, next.TriggerUUID, next.ConnectorPID, next.StartedAtMillis = "node-new-"+uuid.NewString(), uuid.NewString(), 200, old.StartedAtMillis+5000
		successor, err := repository.Prepare(ctx, next, logger)
		if err != nil || successor.Outcome != IngestSessionActive || successor.Generation == incumbent.Generation {
			t.Fatalf("takeover: %+v %v", successor, err)
		}
		if ended, reason := sessionEnded(t, incumbent.Generation); !ended || reason != IngestEndedSupersededByNewNode {
			t.Fatalf("incumbent after takeover: ended=%v reason=%q", ended, reason)
		}
		return next, incumbent.Generation
	}

	t.Run("confirmed incumbent", func(t *testing.T) {
		next, incumbent := takeOver(t, true)
		effect, ok := readSessionEndEffect(t, next.TenantID, incumbent)
		if !ok {
			t.Fatal("takeover of a confirmed publisher queued no offline effect for its stream_end")
		}
		assertSessionEnd(t, effect, next.TenantID, next.InternalName, incumbent, IngestEndedSupersededByNewNode)
		if effect.sessionEndedAtMillis != next.StartedAtMillis {
			t.Fatalf("incumbent ended at %d, want the successor's start %d", effect.sessionEndedAtMillis, next.StartedAtMillis)
		}
		if effect.setNodeOffline || effect.teardown || effect.broadcast || effect.drain {
			t.Fatalf("takeover effect owes state legs %+v; the successor's projection replaces the source", effect)
		}
	})
	t.Run("unconfirmed incumbent", func(t *testing.T) {
		next, incumbent := takeOver(t, false)
		if effect, ok := readSessionEndEffect(t, next.TenantID, incumbent); ok {
			t.Fatalf("takeover of an unconfirmed publisher queued %+v; it wrote no stream_start", effect)
		}
	})
}

// settle_publisher_admission_v1 ends an abandoned execution. When that execution had confirmed, its
// offline effect also owes the session's stream_end at the session's end time; an execution that
// never confirmed gets none.
func TestPublisherSettleQueuesAbandonedConfirmedStreamEnd_RealPG(t *testing.T) {
	useRealPG(t)
	ctx := context.Background()
	repository := NewPublisherAdmissionRepository(db)
	logger := logging.NewLogger()
	abandon := func(t *testing.T, confirmed bool) (IngestSessionRequest, string) {
		t.Helper()
		req := publisherEndRequest("node-" + uuid.NewString())
		prepared, err := repository.Prepare(ctx, req, logger)
		if err != nil || prepared.Outcome != IngestSessionActive {
			t.Fatalf("prepare: %+v %v", prepared, err)
		}
		if confirmed {
			projectAged(t, prepared.Generation, 10*time.Minute)
		}
		if err := repository.CompleteStoppedExecution(ctx, req, prepared.Generation); err != nil {
			t.Fatalf("complete stopped execution: %v", err)
		}
		if ended, reason := sessionEnded(t, prepared.Generation); !ended || reason != IngestEndedAdmissionAbandoned {
			t.Fatalf("abandoned execution: ended=%v reason=%q", ended, reason)
		}
		return req, prepared.Generation
	}

	t.Run("confirmed execution", func(t *testing.T) {
		req, generation := abandon(t, true)
		effect, ok := readSessionEndEffect(t, req.TenantID, generation)
		if !ok {
			t.Fatal("settling a confirmed execution queued no offline effect")
		}
		assertSessionEnd(t, effect, req.TenantID, req.InternalName, generation, IngestEndedAdmissionAbandoned)
		if !effect.setNodeOffline || !effect.teardown || !effect.broadcast {
			t.Fatalf("confirmed execution's offline effect lost its state legs: %+v", effect)
		}
	})
	t.Run("unconfirmed execution", func(t *testing.T) {
		req, generation := abandon(t, false)
		effect, ok := readSessionEndEffect(t, req.TenantID, generation)
		if !ok {
			t.Fatal("settling an execution queued no offline effect")
		}
		if effect.end != nil || !effect.decklogDone {
			t.Fatalf("unconfirmed execution's offline effect owes a stream_end: %+v", effect)
		}
	})
}
