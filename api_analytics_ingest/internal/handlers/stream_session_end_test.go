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

// A stored payload that does not decode cannot be repaired by retrying the
// new end, which would stop its Kafka partition.
func TestCurrentStreamSessionFinalIgnoresUndecodablePayload(t *testing.T) {
	conn := newFakeClickhouseConn()
	conn.addQueryRow("periscope.stream_sessions_final/current_session", "\xff", int64(1), int64(2), "")
	h := NewAnalyticsHandler(conn, logging.NewLogger(), nil)
	session, err := h.currentStreamSessionFinal(context.Background(), uuid.New(), "edge", uuid.New(), "end")
	if err != nil || session != nil {
		t.Fatalf("currentStreamSessionFinal = %+v, %v; want no session and no error", session, err)
	}
}
