package grpcutil

import "github.com/Livepeer-FrameWorks/monorepo/pkg/refusal"

// PublicRefusal returns the public error code and the notice for a refused
// sign-up, sign-in, link, deactivated user or suspended account. A refused
// network answers with the code of any refused sign-up.
func PublicRefusal(err error) (code string, notice refusal.Notice, refused bool) {
	switch {
	case IsAccountSuspended(err), IsSuspendedSignIn(err):
		return AccountSuspendedReason, refusal.Suspended(), true
	case IsAccountDeactivated(err):
		return AccountInactiveReason, refusal.Deactivated(), true
	case IsSignupRefused(err):
		return SignupRefusedReason, refusal.Signup(), true
	case IsNetworkRefused(err):
		return SignupRefusedReason, refusal.Network(), true
	case IsSignupsPaused(err):
		notice = refusal.Signup()
		notice.Message = SignupsPausedMessage
		return SignupsPausedReason, notice, true
	}
	return "", refusal.Notice{}, false
}
