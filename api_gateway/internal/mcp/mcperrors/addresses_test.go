package mcperrors

import (
	"strings"
	"testing"
)

func TestAuthRequiredNamesNoOtherDeployment(t *testing.T) {
	if got := string(authData(t)); strings.Contains(got, "frameworks.network") {
		t.Fatalf("data without GATEWAY_PUBLIC_URL = %s", got)
	}
}
