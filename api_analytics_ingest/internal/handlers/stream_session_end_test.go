package handlers

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
)

func TestStreamSessionEndOutranks(t *testing.T) {
	mistEnd := func(endedAtMS int64, payload string) streamSessionEnd {
		return streamSessionEnd{endedAtMS: endedAtMS, payload: []byte(payload)}
	}
	inferred := func(endedAtMS int64, payload string) streamSessionEnd {
		return streamSessionEnd{inferred: true, endedAtMS: endedAtMS, payload: []byte(payload)}
	}
	// Strongest first.
	ranked := []streamSessionEnd{
		mistEnd(2000, "b"), mistEnd(2000, "a"), mistEnd(1000, "z"),
		inferred(9000, "a"), inferred(3000, "b"), inferred(3000, "a"),
	}
	for i, a := range ranked {
		for j, b := range ranked {
			if got, want := a.outranks(b), i < j; got != want {
				t.Errorf("%+v outranks %+v = %v, want %v", a, b, got, want)
			}
		}
	}
}

// A stored payload that does not decode cannot be repaired by retrying the new
// end, which would stop its Kafka partition. The new end replaces it, and its
// value still reaches the billing comparison.
func TestUndecodableSessionPayloadIsReplacedAndCompared(t *testing.T) {
	conn := newFakeClickhouseConn()
	conn.addQueryRow("periscope.stream_sessions_final/current_session", "media", int64(1000), int64(61000), int64(62000), int64(62000), "")
	conn.addQueryRow("periscope.stream_sessions_final/session_payload", "\xff")
	h := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	session, err := h.currentStreamSessionFinal(context.Background(), uuid.New(), "edge", uuid.New(), "end")
	if err != nil || session == nil {
		t.Fatalf("currentStreamSessionFinal = %+v, %v; want the stored session", session, err)
	}
	if weakest := (streamSessionEnd{inferred: true}); session.end.outranks(weakest) || !weakest.outranks(session.end) {
		t.Errorf("an end without a readable payload outranks an inferred end")
	}
	if session.clusterID != "media" || session.start.startedAtMS != 1000 || session.end.endedAtMS != 61000 {
		t.Errorf("session = %+v, want the stored cluster and span for the billing comparison", session)
	}
}

func TestKeepStartOfRepeatedEnd(t *testing.T) {
	const firstVersionMS = int64(1_000_000)
	latest := firstVersionMS + streamClockSkew.Milliseconds()
	stored := streamStart{startedAtMS: 500, ingestSessionID: "stored"}
	for _, tc := range []struct {
		name         string
		stored       streamStart
		resolved     streamStart
		endedAtMS    int64
		wantResolved bool
	}{
		{"start at the latest possible time", stored, streamStart{latest, "resolved"}, latest + 1000, true},
		{"start just after it", stored, streamStart{latest + 1, "resolved"}, latest + 1000, false},
		{"start without its session", stored, streamStart{600, ""}, 2000, false},
		{"neither start has a session", streamStart{startedAtMS: 500}, streamStart{600, ""}, 2000, true},
		{"stored start at the end", stored, streamStart{400, ""}, 500, true},
		{"stored start just before the end", stored, streamStart{400, ""}, 501, false},
	} {
		session := projectedStreamSession{start: tc.stored, firstVersionMS: firstVersionMS}
		want := tc.stored
		if tc.wantResolved {
			want = tc.resolved
		}
		if got := session.keepStart(tc.resolved, tc.endedAtMS); got != want {
			t.Errorf("%s: keepStart = %+v, want %+v", tc.name, got, want)
		}
	}
}
