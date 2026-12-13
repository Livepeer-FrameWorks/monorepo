package grpcutil

import (
	"fmt"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAccountVerificationRequiredRoundTrip(t *testing.T) {
	err := AccountVerificationRequiredError("https://app.example.com/account/verify")
	if status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != AccountVerificationRequiredMessage {
		t.Fatalf("error = %v", err)
	}
	url, ok := AccountVerificationRequired(fmt.Errorf("wrapped: %w", err))
	if !ok || url != "https://app.example.com/account/verify" {
		t.Fatalf("AccountVerificationRequired = %q, %v", url, ok)
	}
	// Service forwarding keeps the refusal and its URL.
	if url, ok := AccountVerificationRequired(SanitizeError(err)); !ok || url == "" {
		t.Fatal("sanitizing dropped the verification refusal")
	}
	if _, ok := AccountVerificationRequired(status.Error(codes.FailedPrecondition, AccountVerificationRequiredMessage)); ok {
		t.Fatal("a plain status with the same text was taken as the typed refusal")
	}
}

func TestAccountVerificationURL(t *testing.T) {
	if got := AccountVerificationURL("https://app.example.com/"); got != "https://app.example.com/account/verify" {
		t.Fatalf("got %q", got)
	}
	if got := AccountVerificationURL(""); got != "" {
		t.Fatalf("got %q for an unknown web application URL", got)
	}
}

func TestStreamNotPublicIsAPlaybackState(t *testing.T) {
	err := StreamNotPublicError()
	reason, _, ok := PlaybackStreamState(SanitizeError(err))
	if !ok || reason != StreamNotPublicReason || status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("PlaybackStreamState = %q %v (code %s)", reason, ok, status.Code(err))
	}
}
