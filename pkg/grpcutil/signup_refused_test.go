package grpcutil

import (
	"errors"
	"fmt"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSanitizeErrorKeepsSignupRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		err error
		is  func(error) bool
	}{
		"sign-up": {SignupRefusedError(), IsSignupRefused},
		"network": {NetworkRefusedError(), IsNetworkRefused},
		"paused":  {SignupsPausedError(), IsSignupsPaused},
	} {
		err := SanitizeError(fmt.Errorf("register: %w", tc.err))
		if !tc.is(err) || status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s: sanitized error lost its reason: %v", name, err)
		}
	}
	plain := status.Error(codes.PermissionDenied, SignupRefusedMessage)
	if IsSignupRefused(plain) || IsNetworkRefused(SignupRefusedError()) || IsSignupRefused(nil) || IsSignupRefused(errors.New("x")) {
		t.Error("an error without the reason counts as a refused sign-up")
	}
}

func TestDeactivatedUserAndSuspendedAccountAreDifferentSignInRefusals(t *testing.T) {
	deactivated := SanitizeError(fmt.Errorf("login: %w", AccountDeactivatedError()))
	suspended := SanitizeError(fmt.Errorf("login: %w", AccountSuspendedSignInError()))
	if !IsAccountDeactivated(deactivated) || IsSuspendedSignIn(deactivated) {
		t.Errorf("deactivated user = %v", deactivated)
	}
	if !IsSuspendedSignIn(suspended) || IsAccountDeactivated(suspended) {
		t.Errorf("suspended account = %v", suspended)
	}
	for _, err := range []error{deactivated, suspended} {
		if status.Code(err) != codes.Unauthenticated {
			t.Errorf("code = %v, want Unauthenticated", status.Code(err))
		}
	}
}
