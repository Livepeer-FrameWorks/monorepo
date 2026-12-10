package auth

import "testing"

func TestServiceTokenMatchesAcceptsBothConfiguredTokens(t *testing.T) {
	tokens := ServiceTokens{Current: "current-token", Accepted: "rotation-peer"}

	if err := tokens.Validate("current-token"); err != nil {
		t.Fatalf("current token rejected: %v", err)
	}
	if err := tokens.Validate("rotation-peer"); err != nil {
		t.Fatalf("rotation peer rejected while SERVICE_TOKEN_ACCEPTED is set: %v", err)
	}
	if err := tokens.Validate("other-token"); err == nil {
		t.Fatal("a token outside the accepted set was accepted")
	}
	if err := tokens.Validate(""); err == nil {
		t.Fatal("an empty token was accepted")
	}
}

// The peer belongs to SERVICE_TOKEN alone: a verifier checking any other
// secret never accepts it.
func TestServiceTokenMatchesIgnoresThePeerForOtherSecrets(t *testing.T) {
	t.Setenv("SERVICE_TOKEN", "some-other-secret")
	t.Setenv("SERVICE_TOKEN_ACCEPTED", "rotation-peer")
	if ServiceTokenMatches("rotation-peer", "some-other-secret") {
		t.Fatal("the service token rotation peer was accepted for another secret")
	}
	if (ServiceTokens{Accepted: "rotation-peer"}).Matches("rotation-peer") {
		t.Fatal("an empty expected token accepted a caller")
	}
}

func TestServiceTokenMatchesWithoutPeerAcceptsOnlyTheCurrentToken(t *testing.T) {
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
	steps := []struct {
		name   string
		tokens ServiceTokens
	}{
		{"before", ServiceTokens{"old", ""}},
		{"begin", ServiceTokens{"old", "new"}},
		{"promote", ServiceTokens{"new", "old"}},
		{"finish", ServiceTokens{"new", ""}},
	}
	for i := 1; i < len(steps); i++ {
		previous, next := steps[i-1].tokens, steps[i].tokens
		if !previous.Matches(next.Current) {
			t.Fatalf("%s: an un-rolled replica rejects a rolled replica's token", steps[i].name)
		}
		if !next.Matches(previous.Current) {
			t.Fatalf("%s: a rolled replica rejects an un-rolled replica's token", steps[i].name)
		}
	}
	if steps[len(steps)-1].tokens.Matches("old") {
		t.Fatal("the outgoing token is still accepted after finish")
	}
}
