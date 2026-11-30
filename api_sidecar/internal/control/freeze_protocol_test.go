package control

import "testing"

func TestRegistrationAdvertisesMultipartFreeze(t *testing.T) {
	if controlProtocolVersion < 14 {
		t.Fatalf("freezes upload in parts but registration advertises protocol %d", controlProtocolVersion)
	}
}
