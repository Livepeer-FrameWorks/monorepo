package auth

import "testing"

func TestServiceTokenMatchesAcceptsTheRotationPeerOfTheProcessToken(t *testing.T) {
	t.Setenv(ServiceTokenEnv, "current-token")
	t.Setenv(ServiceTokenAcceptedEnv, "rotation-peer")

	if err := ValidateServiceToken("current-token", "current-token"); err != nil {
		t.Fatalf("current token rejected: %v", err)
	}
	if err := ValidateServiceToken("rotation-peer", "current-token"); err != nil {
		t.Fatalf("rotation peer rejected while SERVICE_TOKEN_ACCEPTED is set: %v", err)
	}
	if err := ValidateServiceToken("other-token", "current-token"); err == nil {
		t.Fatal("a token outside the accepted set was accepted")
	}
	if err := ValidateServiceToken("", "current-token"); err == nil {
		t.Fatal("an empty token was accepted")
	}
}

// The peer belongs to SERVICE_TOKEN alone: a verifier checking any other
// secret never accepts it.
func TestServiceTokenMatchesIgnoresThePeerForOtherSecrets(t *testing.T) {
	t.Setenv(ServiceTokenEnv, "current-token")
	t.Setenv(ServiceTokenAcceptedEnv, "rotation-peer")
	if ServiceTokenMatches("rotation-peer", "some-other-secret") {
		t.Fatal("the service token rotation peer was accepted for another secret")
	}
	if ServiceTokenMatches("anything", "") {
		t.Fatal("an empty expected token accepted a caller")
	}
}

func TestServiceTokenMatchesWithoutPeerAcceptsOnlyTheCurrentToken(t *testing.T) {
	t.Setenv(ServiceTokenEnv, "current-token")
	t.Setenv(ServiceTokenAcceptedEnv, "")
	if !ServiceTokenMatches("current-token", "current-token") {
		t.Fatal("current token rejected")
	}
	if ServiceTokenMatches("rotation-peer", "current-token") {
		t.Fatal("a token was accepted with no rotation in progress")
	}
}

// Every pair of replicas in every step of a rotation, where one has rolled to
// the step's env and the other is still on the previous step's env, accepts
// each other's calls: each sends its SERVICE_TOKEN, and the receiver checks it
// against its own SERVICE_TOKEN and SERVICE_TOKEN_ACCEPTED.
func TestServiceTokenRotationStepsNeverRejectAPeerMidRollout(t *testing.T) {
	type replicaEnv struct{ token, accepted string }
	steps := []struct {
		name string
		env  replicaEnv
	}{
		{"before", replicaEnv{"old", ""}},
		{"begin", replicaEnv{"old", "new"}},
		{"promote", replicaEnv{"new", "old"}},
		{"finish", replicaEnv{"new", ""}},
	}
	accepts := func(receiver replicaEnv, presented string) bool {
		t.Setenv(ServiceTokenEnv, receiver.token)
		t.Setenv(ServiceTokenAcceptedEnv, receiver.accepted)
		return ServiceTokenMatches(presented, receiver.token)
	}
	for i := 1; i < len(steps); i++ {
		previous, next := steps[i-1].env, steps[i].env
		if !accepts(previous, next.token) {
			t.Fatalf("%s: an un-rolled replica rejects a rolled replica's token", steps[i].name)
		}
		if !accepts(next, previous.token) {
			t.Fatalf("%s: a rolled replica rejects an un-rolled replica's token", steps[i].name)
		}
	}
	if accepts(steps[len(steps)-1].env, "old") {
		t.Fatal("the outgoing token is still accepted after finish")
	}
}
