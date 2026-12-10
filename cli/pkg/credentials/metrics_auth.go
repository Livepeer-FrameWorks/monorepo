package credentials

import (
	"fmt"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

// VictoriaMetrics and Alertmanager listen on the WireGuard address, which
// every mesh host reaches, so each requires HTTP basic auth there.
const (
	// VictoriaMetricsAuthPasswordKey is the password VictoriaMetrics requires
	// of every API caller as VictoriaMetricsAuthUsername: vmauth's upstream
	// requests, vmalert, a vmagent that writes without vmauth, the local
	// vmagent's scrape of its /metrics, and Grafana's datasource.
	VictoriaMetricsAuthPasswordKey = "VICTORIAMETRICS_AUTH_PASSWORD"
	VictoriaMetricsAuthUsername    = "frameworks"

	// AlertmanagerAuthPasswordKey is the password vmalert (and the local
	// vmagent's scrape) presents to Alertmanager as AlertmanagerAuthUsername.
	// Alertmanager itself holds only AlertmanagerAuthPasswordHashKey, the
	// bcrypt hash its web config requires.
	AlertmanagerAuthPasswordKey     = "ALERTMANAGER_AUTH_PASSWORD"
	AlertmanagerAuthPasswordHashKey = "ALERTMANAGER_AUTH_PASSWORD_BCRYPT"
	AlertmanagerAuthUsername        = "vmalert"
)

// GenerateMetricsAuthMaterial creates the VictoriaMetrics and Alertmanager
// passwords and the Alertmanager hash, for enabling metrics authentication on
// a deployment whose platform secrets already exist.
func GenerateMetricsAuthMaterial() (map[string]string, error) {
	values := map[string]string{}
	for _, key := range []string{VictoriaMetricsAuthPasswordKey, AlertmanagerAuthPasswordKey} {
		value, err := randomHex(32)
		if err != nil {
			return nil, fmt.Errorf("generate %s: %w", key, err)
		}
		values[key] = value
	}
	hash, err := AlertmanagerPasswordHash(values[AlertmanagerAuthPasswordKey])
	if err != nil {
		return nil, err
	}
	values[AlertmanagerAuthPasswordHashKey] = hash
	return values, nil
}

// AlertmanagerPasswordHash returns the bcrypt hash Alertmanager's web config
// stores for password.
func AlertmanagerPasswordHash(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("hash %s: %w", AlertmanagerAuthPasswordKey, err)
	}
	return string(hash), nil
}

// ValidateVictoriaMetricsAuth rejects an absent or placeholder
// VictoriaMetrics password.
func ValidateVictoriaMetricsAuth(password string) error {
	if isMissing(strings.TrimSpace(password)) {
		return fmt.Errorf("%s is required when the manifest declares VictoriaMetrics; generate it with `frameworks cluster secrets generate-metrics-auth --out <file>` and import it into the SOPS-managed shared env", VictoriaMetricsAuthPasswordKey)
	}
	return nil
}

// ValidateAlertmanagerAuth rejects an absent password, an absent hash, or a
// hash of a different password, so Alertmanager never starts with a web
// config vmalert cannot pass.
func ValidateAlertmanagerAuth(password, hash string) error {
	password, hash = strings.TrimSpace(password), strings.TrimSpace(hash)
	if isMissing(password) || isMissing(hash) {
		return fmt.Errorf("%s and %s are required when the manifest declares Alertmanager; generate them with `frameworks cluster secrets generate-metrics-auth --out <file>` and import them into the SOPS-managed shared env", AlertmanagerAuthPasswordKey, AlertmanagerAuthPasswordHashKey)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)); err != nil {
		return fmt.Errorf("%s is not a bcrypt hash of %s: %w", AlertmanagerAuthPasswordHashKey, AlertmanagerAuthPasswordKey, err)
	}
	return nil
}
