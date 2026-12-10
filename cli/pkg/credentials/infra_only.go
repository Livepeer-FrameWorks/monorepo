package credentials

import "slices"

// infraOnlySecretKeys are shared secrets that configure data-plane
// infrastructure (brokers, databases, metrics, alerting). The CLI renders them
// into the infrastructure roles and derives any per-service credential from
// them; no platform service or auxiliary app reads them, so service env
// rendering drops them and root on a host that runs only services does not
// yield them.
var infraOnlySecretKeys = []string{
	KafkaSCRAMRootSecretKey,
	ClickHouseClusterSecretKey,
}

// IsInfraOnlySecret reports whether key is a shared secret that never renders
// into a service env.
func IsInfraOnlySecret(key string) bool {
	return slices.Contains(infraOnlySecretKeys, key)
}

// InfraOnlySecretKeys returns the infrastructure-only shared secret keys.
func InfraOnlySecretKeys() []string {
	return slices.Clone(infraOnlySecretKeys)
}
