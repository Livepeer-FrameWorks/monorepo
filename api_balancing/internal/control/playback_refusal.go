package control

import "errors"

// PlaybackRefusal is a decision to refuse a viewer, such as an owner who is
// suspended or out of balance. MistServer is told that the request is denied
// for Reason. A plain error is answered as an unavailable handler, which
// players retry. Cause, when set, is the error the decision came from.
type PlaybackRefusal struct {
	Reason  string
	Message string
	Cause   error
}

func (e *PlaybackRefusal) Error() string { return e.Message }

func (e *PlaybackRefusal) Unwrap() error { return e.Cause }

// PlaybackUndecided is a viewer request Foghorn cannot decide because of a
// fault of its own, such as Commodore unreachable while the cell's signed
// authority cannot answer. Helmsman may then admit on its saved playback
// grant. Billing that cannot be read, placement faults and a starting source
// are not this: they stay retryable.
type PlaybackUndecided struct {
	Message string
	Cause   error
}

func (e *PlaybackUndecided) Error() string { return e.Message }

func (e *PlaybackUndecided) Unwrap() error { return e.Cause }

func playbackUndecided(err error) bool {
	var undecided *PlaybackUndecided
	return errors.As(err, &undecided)
}

// Stages a viewer request can be unavailable at. Each is one value of the
// reason that `cluster diagnose playback` and the playback_unavailable_total
// metric show, with a _timeout suffix when the stage ran out of time.
const (
	PlaybackStageBilling   = "billing"
	PlaybackStagePlacement = "placement"
	PlaybackStageViewer    = "viewer_start"
	PlaybackStageSource    = "source"
)

// PlaybackUnavailable is a viewer request that failed at Stage for a fault
// that a retry can clear. It is answered as an unavailable handler, like any
// plain error; Stage makes the answer's reason observable.
type PlaybackUnavailable struct {
	Stage string
	Err   error
}

func (e *PlaybackUnavailable) Error() string { return e.Err.Error() }

func (e *PlaybackUnavailable) Unwrap() error { return e.Err }
