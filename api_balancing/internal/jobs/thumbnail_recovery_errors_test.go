package jobs

import (
	"errors"
	"testing"

	"frameworks/api_balancing/internal/control"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
)

// Every row error of a pass is logged with its phase and attempt, so the row
// that keeps failing can be found.
func TestThumbnailRecoveryLogsEachRowErrorWithItsAttempt(t *testing.T) {
	logger, hook := logrustest.NewNullLogger()
	logger.SetLevel(logrus.DebugLevel)
	job := &ThumbnailRecoveryJob{logger: logger}
	err := errors.Join(
		&control.ThumbnailRecoveryError{Phase: "superseded", Operation: "settle", AttemptID: "bad-1", Cause: errors.New("refused")},
		&control.ThumbnailRecoveryError{Phase: "expired", Operation: "select", Cause: errors.New("timeout")},
	)
	if n := job.logThumbnailRecoveryErrors(err); n != 2 {
		t.Fatalf("counted %d errors, want 2", n)
	}
	entries := hook.AllEntries()
	if len(entries) != 2 || entries[0].Data["attempt_id"] != "bad-1" || entries[0].Data["phase"] != "superseded" || entries[1].Data["phase"] != "expired" {
		t.Fatalf("logged %d entries: %+v", len(entries), entries)
	}
	if n := job.logThumbnailRecoveryErrors(nil); n != 0 {
		t.Fatalf("nil error counted as %d", n)
	}
}
