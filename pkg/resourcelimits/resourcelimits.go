// Package resourcelimits holds the per-account bounds on stored streams and
// restream destinations. They bound what one account can make the platform
// store and open, not what a plan includes: every tier has the same values.
package resourcelimits

const (
	// RestreamTargetsPerStream bounds a stream's restream destinations, and
	// the restream outputs one live stream may run at once. The product knows
	// five platforms plus custom destinations; twenty leaves room for several
	// accounts on each.
	RestreamTargetsPerStream = 20

	// RestreamTargetsPerTenant bounds an account's restream destinations over
	// all of its streams.
	RestreamTargetsPerTenant = 1000

	// StreamsPerTenant bounds the streams an account may keep. A stream is
	// permanent and reused across broadcasts, so a channel needs one; the
	// bound leaves room for an application that gives each of its own users
	// a stream.
	StreamsPerTenant = 2000
)
