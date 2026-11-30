package control

import (
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// An event the database refuses cannot succeed before its schema changes, so it is retried less often
// than one that failed for a passing reason, but it is still retried.
func TestRefusedTriggerIsRetriedSlowly(t *testing.T) {
	now := time.Now()
	for code, want := range map[ipcpb.TriggerAckErrorCode]time.Duration{
		ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_DATABASE_REJECTED:      time.Minute,
		ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_DOWNSTREAM_UNAVAILABLE: triggerForwarderTickInterval,
		ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_KAFKA_PUBLISH:          triggerForwarderTickInterval,
		ipcpb.TriggerAckErrorCode_TRIGGER_ACK_ERROR_INTERNAL:               triggerForwarderTickInterval,
	} {
		id := "retry-delay-" + code.String()
		t.Cleanup(func() { clearTriggerRetry(id) })
		deferTriggerRetry(id, now, triggerRetryDelay(code))
		if !triggerRetryDeferred(id, now.Add(want-time.Second)) {
			t.Errorf("%s is retried before %s", code, want)
		}
		if triggerRetryDeferred(id, now.Add(want)) {
			t.Errorf("%s is not retried after %s", code, want)
		}
	}
}
