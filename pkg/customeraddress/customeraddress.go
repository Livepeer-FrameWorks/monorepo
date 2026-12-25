// Package customeraddress names the kinds of address a customer gives the
// platform to connect to. The service that stores a kind admits it by that
// kind's rule, and TestCustomerAddressInventory in the gateway's resolvers
// registers every URL-like field of the public API under one.
package customeraddress

// Kind is what the platform connects to an address for.
type Kind string

const (
	// VideoImport is the source of a VOD imported from a URL, fetched by an edge.
	VideoImport Kind = "video_import"
	// PullSource is the source of a pull stream, read by an edge.
	PullSource Kind = "pull_source"
	// PushTarget is a restream destination, written to by an edge.
	PushTarget Kind = "push_target"
	// PlaybackWebhook is a playback-auth webhook, called by Foghorn.
	PlaybackWebhook Kind = "playback_webhook"
	// EventWebhook is an outbound event webhook endpoint, called by Bosun.
	EventWebhook Kind = "event_webhook"
)
