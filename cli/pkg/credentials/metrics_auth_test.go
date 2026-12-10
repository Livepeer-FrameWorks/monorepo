package credentials

import "testing"

func TestGenerateMetricsAuthMaterialHashesTheAlertmanagerPassword(t *testing.T) {
	material, err := GenerateMetricsAuthMaterial()
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateVictoriaMetricsAuth(material[VictoriaMetricsAuthPasswordKey]); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAlertmanagerAuth(material[AlertmanagerAuthPasswordKey], material[AlertmanagerAuthPasswordHashKey]); err != nil {
		t.Fatal(err)
	}
	if material[AlertmanagerAuthPasswordHashKey] == material[AlertmanagerAuthPasswordKey] {
		t.Fatal("the Alertmanager web config would carry the plaintext password")
	}
}

func TestValidateMetricsAuthRefusesPlaceholdersAndMismatchedHashes(t *testing.T) {
	for _, password := range []string{"", "change-me"} {
		if ValidateVictoriaMetricsAuth(password) == nil {
			t.Errorf("VictoriaMetrics password %q accepted", password)
		}
	}
	hash, err := AlertmanagerPasswordHash("right")
	if err != nil {
		t.Fatal(err)
	}
	if ValidateAlertmanagerAuth("wrong", hash) == nil {
		t.Error("a hash of another password accepted")
	}
	if ValidateAlertmanagerAuth("right", "change-me") == nil {
		t.Error("a placeholder hash accepted")
	}
}

func TestGenerateSharedDeploymentMaterialIncludesMetricsAuth(t *testing.T) {
	values, err := GenerateSharedDeploymentMaterial()
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateVictoriaMetricsAuth(values[VictoriaMetricsAuthPasswordKey]); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAlertmanagerAuth(values[AlertmanagerAuthPasswordKey], values[AlertmanagerAuthPasswordHashKey]); err != nil {
		t.Fatal(err)
	}
}

// A missing or stale hash is derived from the password, so
// ALERTMANAGER_AUTH_PASSWORD alone rotates Alertmanager's credential.
func TestGenerateIfMissingDerivesTheAlertmanagerHash(t *testing.T) {
	env := map[string]string{AlertmanagerAuthPasswordKey: "am-pass", AlertmanagerAuthPasswordHashKey: "change-me"}
	if _, err := GenerateIfMissing(env); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAlertmanagerAuth("am-pass", env[AlertmanagerAuthPasswordHashKey]); err != nil {
		t.Fatal(err)
	}
}
