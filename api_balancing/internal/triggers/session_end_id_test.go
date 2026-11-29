package triggers

import (
	"testing"

	"frameworks/api_balancing/internal/control"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ingestsession"
	"github.com/google/uuid"
)

// Periscope recognizes a session's end by the id Foghorn gives it.
func TestSessionEndEventIDMatchesPeriscope(t *testing.T) {
	sessionID := uuid.NewString()
	if got, want := ingestsession.EndEventID(sessionID), control.SessionEndEventID(sessionID); got != want {
		t.Fatalf("ingestsession.EndEventID = %s, Foghorn stamps %s", got, want)
	}
}
