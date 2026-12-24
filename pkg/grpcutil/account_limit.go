package grpcutil

import (
	"fmt"
	"strconv"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/protoadapt"
	"google.golang.org/protobuf/types/known/durationpb"
)

const (
	// AccountLimitErrorDomain is the ErrorInfo domain of the account limit
	// refusals below.
	AccountLimitErrorDomain = "accounts.frameworks.network"
	// ResourceLimitReachedReason marks a refused addition to a bounded
	// collection. Waiting does not help; removing an item does.
	ResourceLimitReachedReason = "RESOURCE_LIMIT_REACHED"
	// SignupRateLimitedReason marks a refused account creation that succeeds
	// after the attached delay.
	SignupRateLimitedReason = "SIGNUP_RATE_LIMITED"
)

// LimitedResource names a bounded collection in ResourceLimitError.
type LimitedResource string

const (
	LimitedStreams               LimitedResource = "streams"
	LimitedStreamRestreamTargets LimitedResource = "stream_restream_targets"
	LimitedTenantRestreamTargets LimitedResource = "account_restream_targets"
	LimitedEnabledTargets        LimitedResource = "stream_enabled_restream_targets"
	LimitedAPITokens             LimitedResource = "api_tokens"
	LimitedLinkedWallets         LimitedResource = "linked_wallets"
	LimitedOpenTopups            LimitedResource = "open_topups"
)

func resourceLimitMessage(resource LimitedResource, limit int) (string, bool) {
	switch resource {
	case LimitedStreams:
		return fmt.Sprintf("this account has reached its limit of %d streams; delete one before creating another", limit), true
	case LimitedStreamRestreamTargets:
		return fmt.Sprintf("this stream has reached its limit of %d restream destinations; delete one before adding another", limit), true
	case LimitedTenantRestreamTargets:
		return fmt.Sprintf("this account has reached its limit of %d restream destinations; delete one before adding another", limit), true
	case LimitedEnabledTargets:
		return fmt.Sprintf("this stream already has %d enabled restream destinations; disable one before enabling another", limit), true
	case LimitedAPITokens:
		return fmt.Sprintf("this account has reached its limit of %d API tokens; revoke one before creating another", limit), true
	case LimitedLinkedWallets:
		return fmt.Sprintf("you have reached the limit of %d linked wallets; unlink one before linking another", limit), true
	case LimitedOpenTopups:
		return fmt.Sprintf("this account already has %d unpaid top-ups open; pay one of them or wait until they expire", limit), true
	}
	return "", false
}

// ResourceLimitError refuses an addition to resource, which already holds
// limit items or more.
func ResourceLimitError(resource LimitedResource, limit int) error {
	message, known := resourceLimitMessage(resource, limit)
	if !known {
		message = "resource limit reached"
	}
	return withDetails(status.New(codes.ResourceExhausted, message), &errdetails.ErrorInfo{
		Domain: AccountLimitErrorDomain, Reason: ResourceLimitReachedReason,
		Metadata: map[string]string{"resource": string(resource), "limit": strconv.Itoa(limit)},
	})
}

// ResourceLimitState reads a ResourceLimitError. The message is rebuilt from
// the resource and limit, so no backend text reaches the caller.
func ResourceLimitState(err error) (message string, resource LimitedResource, limit int, ok bool) {
	info, _ := accountLimitInfo(err, ResourceLimitReachedReason)
	if info == nil {
		return "", "", 0, false
	}
	resource = LimitedResource(info.GetMetadata()["resource"])
	limit, parseErr := strconv.Atoi(info.GetMetadata()["limit"])
	if parseErr != nil || limit <= 0 {
		return "", "", 0, false
	}
	message, ok = resourceLimitMessage(resource, limit)
	return message, resource, limit, ok
}

// SignupRateLimitedMessage is the public text of a SignupRateLimitedError.
const SignupRateLimitedMessage = "too many new accounts were created from this network; try again later"

// SignupRateLimitedError refuses creating an account until retryAfter passed.
func SignupRateLimitedError(retryAfter time.Duration) error {
	return withDetails(status.New(codes.ResourceExhausted, SignupRateLimitedMessage),
		&errdetails.ErrorInfo{Domain: AccountLimitErrorDomain, Reason: SignupRateLimitedReason},
		&errdetails.RetryInfo{RetryDelay: durationpb.New(retryAfter)})
}

// SignupRateLimited reads a SignupRateLimitedError and its delay, which is at
// least one second.
func SignupRateLimited(err error) (retryAfter time.Duration, ok bool) {
	info, st := accountLimitInfo(err, SignupRateLimitedReason)
	if info == nil {
		return 0, false
	}
	for _, detail := range st.Details() {
		if retry, isRetry := detail.(*errdetails.RetryInfo); isRetry {
			retryAfter = retry.GetRetryDelay().AsDuration()
		}
	}
	return max(retryAfter, time.Second), true
}

func withDetails(st *status.Status, details ...protoadapt.MessageV1) error {
	detailed, err := st.WithDetails(details...)
	if err != nil {
		return st.Err()
	}
	return detailed.Err()
}

func accountLimitInfo(err error, reason string) (*errdetails.ErrorInfo, *status.Status) {
	st, valid := statusFromError(err)
	if !valid || st.Code() != codes.ResourceExhausted {
		return nil, nil
	}
	for _, detail := range st.Details() {
		if info, isInfo := detail.(*errdetails.ErrorInfo); isInfo && info.GetDomain() == AccountLimitErrorDomain && info.GetReason() == reason {
			return info, st
		}
	}
	return nil, nil
}
