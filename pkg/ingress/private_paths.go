package ingress

// PrivatePaths returns the request paths no published site forwards: every
// FrameWorks service answers Prometheus on /metrics (with or without the
// trailing slash), and scrapers dial the service itself.
func PrivatePaths() []string {
	return []string{"/metrics", "/metrics/"}
}
