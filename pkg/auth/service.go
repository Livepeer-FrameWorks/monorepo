package auth

import (
	"crypto/subtle"
	"errors"
	"strings"
)

var (
	ErrMissingServiceToken = errors.New("service token not provided")
	ErrInvalidServiceToken = errors.New("invalid service token")
)

// ServiceTokens holds the shared bearer token and the optional token accepted
// during rotation. A caller sends only Current.
type ServiceTokens struct {
	Current  string
	Accepted string
}

// Matches compares a presented token with both configured tokens. An empty
// current token disables service authentication.
func (tokens ServiceTokens) Matches(presented string) bool {
	presented = strings.TrimSpace(presented)
	current := strings.TrimSpace(tokens.Current)
	if presented == "" || current == "" {
		return false
	}
	accepted := strings.TrimSpace(tokens.Accepted)
	return subtle.ConstantTimeCompare([]byte(presented), []byte(current))|
		subtle.ConstantTimeCompare([]byte(presented), []byte(accepted)) == 1
}

// Validate checks a presented service credential.
func (tokens ServiceTokens) Validate(token string) error {
	if token == "" {
		return ErrMissingServiceToken
	}
	if !tokens.Matches(token) {
		return ErrInvalidServiceToken
	}
	return nil
}

// ServiceTokenMatches checks a single service credential.
func ServiceTokenMatches(presented, expected string) bool {
	return ServiceTokens{Current: expected}.Matches(presented)
}

// ValidateServiceToken validates a single service credential.
func ValidateServiceToken(token, expectedToken string) error {
	return ServiceTokens{Current: expectedToken}.Validate(token)
}
