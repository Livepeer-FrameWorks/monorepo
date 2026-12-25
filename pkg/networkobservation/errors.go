package networkobservation

import "errors"

// ErrNetworkMismatch is returned when a chain endpoint serves another network
// than the configured one.
var ErrNetworkMismatch = errors.New("network mismatch")
