package control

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
