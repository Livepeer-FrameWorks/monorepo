// Package resourcelimits holds the per-account bounds on stored streams,
// restream destinations and credentials. They bound what one account can make the platform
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

	// APITokensPerTenant bounds an account's usable API tokens. Each token has
	// its own request budget; one per integration needs far fewer.
	APITokensPerTenant = 50

	// WalletsPerUser bounds the wallets one user may sign in with.
	WalletsPerUser = 10

	// OpenTopupsPerTenant bounds an account's unpaid top-ups of one kind, card
	// checkouts or crypto deposit addresses, until each is paid or expires.
	OpenTopupsPerTenant = 10
)
