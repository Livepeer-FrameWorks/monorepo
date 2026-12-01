package control

import (
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func updateResultMsg() *ipcpb.ControlMessage {
	return updateResultMessage("", &ipcpb.UpdateApplyResult{
		NodeId: "node-1", TargetRelease: "stable:v1",
		Components: []*ipcpb.ComponentApplyResult{{Component: "mist", Version: "v1", Success: true}},
	})
}

// Foghorn fails an update at its deadline, so its result must not wait longer
// with every refusal. It is due again at each heartbeat.
func TestRefusedUpdateResultIsDueAtEveryHeartbeat(t *testing.T) {
	f := newDurableOutboxFixture(t)
	conn := f.connect("a")
	f.send(updateResultMsg())
	for tries := 1; tries <= 40; tries++ {
		sent := sentOn(conn)
		if len(sent) != tries || sent[tries-1].GetUpdateApplyResult() == nil {
			t.Fatalf("%d sends after %d heartbeats (%s), want %d", len(sent), tries-1, time.Duration(tries-1)*controlHeartbeatInterval, tries)
		}
		f.refuse(conn, sent[tries-1].GetDurableDeliveryId())
		f.now = f.now.Add(updateResultRetryDelay - time.Millisecond)
		f.drain(conn)
		if got := len(sentOn(conn)); got != tries {
			t.Fatalf("resent before %s", updateResultRetryDelay)
		}
		f.now = f.now.Add(controlHeartbeatInterval - updateResultRetryDelay + time.Millisecond)
		f.drain(conn)
	}
}

// The connection can end before Foghorn answers a resend. The next connection
// sends the result at once.
func TestRefusedUpdateResultIsResentOnTheNextConnection(t *testing.T) {
	f := newDurableOutboxFixture(t)
	conn := f.connect("a")
	f.send(updateResultMsg())
	id := sentOn(conn)[0].GetDurableDeliveryId()
	f.refuse(conn, id)
	f.now = f.now.Add(controlHeartbeatInterval)
	f.drain(conn)
	if got := len(sentOn(conn)); got < 2 {
		t.Fatalf("%d sends, want the resend that loses its connection", got)
	}
	next := f.connect("b")
	f.drain(next)
	if sent := sentOn(next); len(sent) != 1 || sent[0].GetDurableDeliveryId() != id {
		t.Fatalf("the next connection sent %v, want the same result at once", sent)
	}
}
