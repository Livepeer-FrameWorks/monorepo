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
