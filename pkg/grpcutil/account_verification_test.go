package grpcutil

import (
	"fmt"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAccountVerificationRequiredRoundTrip(t *testing.T) {
	const restream = "Verify your account (add a card with no charge, or top up) to restream to other platforms."
	err := AccountVerificationRequiredError(VerifiedRestream, "https://app.example.com/account/verify")
	if status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != restream {
		t.Fatalf("error = %v", err)
	}
	message, url, ok := AccountVerificationRequired(fmt.Errorf("wrapped: %w", err))
	if !ok || message != restream || url != "https://app.example.com/account/verify" {
		t.Fatalf("AccountVerificationRequired = %q, %q, %v", message, url, ok)
	}
	// Service forwarding keeps the refusal and its URL.
	if message, url, ok := AccountVerificationRequired(SanitizeError(err)); !ok || message != restream || url == "" {
		t.Fatal("sanitizing dropped the verification refusal")
	}
	if _, _, ok := AccountVerificationRequired(status.Error(codes.FailedPrecondition, restream)); ok {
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
