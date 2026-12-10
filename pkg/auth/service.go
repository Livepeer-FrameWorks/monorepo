package auth

import (
	"crypto/subtle"
	"errors"
	"os"
	"strings"
)

var (
	ErrMissingServiceToken = errors.New("service token not provided")
	ErrInvalidServiceToken = errors.New("invalid service token")
)

// ServiceTokenEnv is the token every service sends on internal calls and
// accepts on them.
const ServiceTokenEnv = "SERVICE_TOKEN"

// ServiceTokenAcceptedEnv names the one other service token a receiver
// accepts while SERVICE_TOKEN rotates. Nothing ever sends it. It holds the
// incoming token while every replica learns to accept it, then the outgoing
// token while every replica switches to sending the new one, so a replica
// that has not rolled yet and one that has always accept each other's calls.
const ServiceTokenAcceptedEnv = "SERVICE_TOKEN_ACCEPTED"

// ServiceTokenMatches reports whether presented is a service token this
// process accepts: expected itself, or, when expected is this process's
// SERVICE_TOKEN, the SERVICE_TOKEN_ACCEPTED rotation peer. The accepted token
// is read from the environment on every call because a config reload
// (pkg/config.ReloadFromFile) applies a rotation step without a restart. Every
// comparison runs in constant time.
func ServiceTokenMatches(presented, expected string) bool {
	presented = strings.TrimSpace(presented)
	expected = strings.TrimSpace(expected)
	if presented == "" || expected == "" {
		return false
	}
	match := subtle.ConstantTimeCompare([]byte(presented), []byte(expected))
	accepted := strings.TrimSpace(os.Getenv(ServiceTokenAcceptedEnv))
	current := strings.TrimSpace(os.Getenv(ServiceTokenEnv))
	if accepted != "" && current != "" && subtle.ConstantTimeCompare([]byte(expected), []byte(current)) == 1 {
		match |= subtle.ConstantTimeCompare([]byte(presented), []byte(accepted))
	}
	return match == 1
}

// ValidateServiceToken validates a service-to-service auth token against the
// tokens ServiceTokenMatches accepts.
func ValidateServiceToken(token string, expectedToken string) error {
	if token == "" {
		return ErrMissingServiceToken
	}
	if !ServiceTokenMatches(token, expectedToken) {
		return ErrInvalidServiceToken
	}
	return nil
}
