package grpcutil

import (
	"fmt"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestResourceLimitSurvivesForwarding(t *testing.T) {
	for _, resource := range []LimitedResource{LimitedStreams, LimitedStreamRestreamTargets, LimitedTenantRestreamTargets, LimitedEnabledTargets} {
		err := SanitizeError(fmt.Errorf("forward: %w", ResourceLimitError(resource, 7)))
		message, got, limit, ok := ResourceLimitState(err)
		if !ok || got != resource || limit != 7 || message == "" || status.Code(err) != codes.ResourceExhausted {
			t.Errorf("%s forwarded as %q %s %d %v (%v)", resource, message, got, limit, ok, err)
		}
	}
	if _, _, _, ok := ResourceLimitState(StorageLimitError(1, 1, 1)); ok {
		t.Error("a storage refusal was read as a resource limit")
	}
	if _, _, _, ok := ResourceLimitState(ResourceLimitError("made-up", 7)); ok {
		t.Error("an unknown resource was presented")
	}
}

func TestSignupRateLimitSurvivesForwarding(t *testing.T) {
	retryAfter, ok := SignupRateLimited(SanitizeError(fmt.Errorf("forward: %w", SignupRateLimitedError(90*time.Second))))
	if !ok || retryAfter != 90*time.Second {
		t.Fatalf("forwarded delay = %v %v, want 90s", retryAfter, ok)
	}
	if retryAfter, ok = SignupRateLimited(SignupRateLimitedError(0)); !ok || retryAfter != time.Second {
		t.Fatalf("zero delay = %v %v, want 1s", retryAfter, ok)
	}
	if _, ok = SignupRateLimited(ResourceLimitError(LimitedStreams, 7)); ok {
		t.Fatal("a resource limit was read as a sign-up rate limit")
	}
}
