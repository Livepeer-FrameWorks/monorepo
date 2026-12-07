package control

import (
	"errors"
	"testing"
	"time"
)

// A restart request goes only to a Helmsman that still runs on a stream it
// registered before its update's warm-up began, and only once the new
// Helmsman had time to connect by itself.
func TestRestartRequestOnlyOnTheStreamThatDeliveredTheResult(t *testing.T) {
	warmingSince := time.Now().Add(-time.Minute)
	for name, tc := range map[string]struct {
		registered, since time.Time
		want              bool
	}{
		"old stream, after the wait":       {warmingSince.Add(-time.Minute), warmingSince, true},
		"old stream, before the wait":      {time.Now().Add(-time.Hour), time.Now(), false},
		"stream registered after the warm": {warmingSince.Add(time.Second), warmingSince, false},
	} {
		t.Run(name, func(t *testing.T) {
			ensureRegistry(t)
			stream := &fakeControlStream{}
			installConn("node-1", &conn{stream: stream, release: make(chan struct{}), registeredAt: tc.registered})
			sent := RequestHelmsmanRestart("node-1", "attempt-1", "stable:v2", "v2", tc.since)
			if sent != tc.want || len(stream.sent) != map[bool]int{true: 1, false: 0}[tc.want] {
				t.Fatalf("sent = %t, messages %v; want sent %t", sent, stream.sent, tc.want)
			}
			if tc.want {
				msg := stream.sent[0]
				if msg.GetRequestId() != "attempt-1" || msg.GetHelmsmanRestartRequest().GetHelmsmanVersion() != "v2" ||
					msg.GetHelmsmanRestartRequest().GetTargetRelease() != "stable:v2" {
					t.Fatalf("sent %v, want a restart request for v2 of attempt-1", msg)
				}
			}
		})
	}

	ensureRegistry(t)
	if RequestHelmsmanRestart("node-1", "attempt-1", "stable:v2", "v2", warmingSince) {
		t.Fatal("without a connection here a restart request was sent")
	}
}

// A restart request that could not be sent is logged as such, not as a held
// update.
func TestRestartRequestSendFailureIsLoggedAsItself(t *testing.T) {
	ensureRegistry(t)
	hook := captureRegistryLog(t)
	installConn("node-1", &conn{stream: &fakeControlStream{err: errors.New("stream closed")}, release: make(chan struct{}), registeredAt: time.Now().Add(-time.Hour)})
	if RequestHelmsmanRestart("node-1", "attempt-1", "stable:v2", "v2", time.Now().Add(-time.Minute)) {
		t.Fatal("a request whose send failed counts as sent")
	}
	for _, entry := range hook.AllEntries() {
		if entry.Message == "Helmsman restart request not sent" && entry.Data["node_id"] == "node-1" && entry.Data["attempt_id"] == "attempt-1" {
			return
		}
	}
	t.Fatalf("log entries %v, want \"Helmsman restart request not sent\" for node-1", hook.AllEntries())
}
