package quartermasterpb

// Node statuses are shared by lifecycle mutations and processing inventory.
const (
	NodeStatusActive      = "active"
	NodeStatusOffline     = "offline"
	NodeStatusMaintenance = "maintenance"
	NodeStatusRetired     = "retired"
	NodeStatusEvicted     = "evicted"
)

// NodeStatusIsTerminal reports whether a node is retired or evicted. Only a
// platform operator or a service returns such a node to operation.
func NodeStatusIsTerminal(status string) bool {
	return status == NodeStatusRetired || status == NodeStatusEvicted
}
