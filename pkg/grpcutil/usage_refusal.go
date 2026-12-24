package grpcutil

import (
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

// UsageRefusal is the public error code of a refused assistant or support
// request.
type UsageRefusal string

const (
	// AssistantStandingRequired refuses the assistant to an account with
	// neither a verified mailbox nor a payment.
	AssistantStandingRequired UsageRefusal = "ASSISTANT_VERIFICATION_REQUIRED"
	// AssistantRateLimited refuses an account that spent its hourly budget.
	AssistantRateLimited UsageRefusal = "ASSISTANT_RATE_LIMITED"
	// SupportRateLimited refuses more support conversations or messages for now.
	SupportRateLimited UsageRefusal = "SUPPORT_RATE_LIMITED"
	// MessageTooLong refuses an assistant or support message, or a support
	// subject, over its length limit.
	MessageTooLong UsageRefusal = "MESSAGE_TOO_LONG"
)

func usageRefusalText(refusal UsageRefusal) (codes.Code, string) {
	switch refusal {
	case AssistantStandingRequired:
		return codes.FailedPrecondition, "verify an email address or add a payment before using the assistant"
	case AssistantRateLimited:
		return codes.ResourceExhausted, "this account has used its assistant requests for this hour; try again later"
	case SupportRateLimited:
		return codes.ResourceExhausted, "too many support messages from this account; try again later"
	case MessageTooLong:
		return codes.InvalidArgument, "a message may have at most 10,000 characters and a subject at most 500"
	}
	return codes.Unknown, ""
}

// UsageRefusalError refuses a request with refusal's public text. A positive
// retryAfter is attached as the delay after which it may succeed.
func UsageRefusalError(refusal UsageRefusal, retryAfter time.Duration) error {
	code, message := usageRefusalText(refusal)
	info := &errdetails.ErrorInfo{Domain: AccountLimitErrorDomain, Reason: string(refusal)}
	if retryAfter <= 0 {
		return withDetails(status.New(code, message), info)
	}
	return withDetails(status.New(code, message), info, &errdetails.RetryInfo{RetryDelay: durationpb.New(retryAfter)})
}

// UsageRefusalState reads a UsageRefusalError. The message is rebuilt from the
// refusal, so no backend text reaches the caller.
func UsageRefusalState(err error) (refusal UsageRefusal, message string, ok bool) {
	st, valid := statusFromError(err)
	if !valid {
		return "", "", false
	}
	for _, detail := range st.Details() {
		info, isInfo := detail.(*errdetails.ErrorInfo)
		if !isInfo || info.GetDomain() != AccountLimitErrorDomain {
			continue
		}
		refusal = UsageRefusal(info.GetReason())
		if code, text := usageRefusalText(refusal); text != "" && code == st.Code() {
			return refusal, text, true
		}
	}
	return "", "", false
}
