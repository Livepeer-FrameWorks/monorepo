package grpcutil

import (
	"fmt"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestUsageRefusalSurvivesWrapping(t *testing.T) {
	for _, want := range []UsageRefusal{AssistantStandingRequired, AssistantRateLimited, SupportRateLimited, MessageTooLong} {
		err := UsageRefusalError(want, time.Minute)
		got, message, ok := UsageRefusalState(fmt.Errorf("failed to start: %w", err))
		if !ok || got != want || message == "" || message != status.Convert(err).Message() {
			t.Errorf("%s read back as %q, %q, %v", want, got, message, ok)
		}
	}
}

func TestUsageRefusalIgnoresOtherErrors(t *testing.T) {
	for _, err := range []error{nil, status.Error(codes.ResourceExhausted, "internal text"), ResourceLimitError(LimitedStreams, 3), SignupRateLimitedError(time.Minute)} {
		if refusal, _, ok := UsageRefusalState(err); ok {
			t.Errorf("%v read as %s", err, refusal)
		}
	}
}
