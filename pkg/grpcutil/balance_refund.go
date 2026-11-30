package grpcutil

import (
	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// BalanceRefundReviewRequiredReason refuses an operator's wallet credit until
// the operator confirms it is separate from the tenant's latest staff refund.
const BalanceRefundReviewRequiredReason = "BALANCE_REFUND_REVIEW_REQUIRED"

const (
	billingErrorDomain       = "billing.frameworks.network"
	balanceRefundIDMetadata  = "refund_id"
	balanceRefundReviewToken = "This customer has a staff card refund. Credit for the same purchase would pay them twice."
)

// BalanceRefundReviewRequired is that refusal. The refund ID is a structured
// detail only, so the message never carries it into logs.
func BalanceRefundReviewRequired(refundID string) error {
	st := status.New(codes.FailedPrecondition, balanceRefundReviewToken)
	detailed, err := st.WithDetails(&errdetails.ErrorInfo{
		Domain: billingErrorDomain, Reason: BalanceRefundReviewRequiredReason,
		Metadata: map[string]string{"public_message": balanceRefundReviewToken, balanceRefundIDMetadata: refundID},
	})
	if err != nil {
		return st.Err()
	}
	return detailed.Err()
}

// BalanceRefundConflict returns the refund a BalanceRefundReviewRequired
// refusal names. It is false for any other error and for a malformed ID.
func BalanceRefundConflict(err error) (string, bool) {
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.FailedPrecondition {
		return "", false
	}
	for _, detail := range st.Details() {
		info, isInfo := detail.(*errdetails.ErrorInfo)
		if !isInfo || info.GetDomain() != billingErrorDomain || info.GetReason() != BalanceRefundReviewRequiredReason {
			continue
		}
		refund, parseErr := uuid.Parse(info.GetMetadata()[balanceRefundIDMetadata])
		return refund.String(), parseErr == nil
	}
	return "", false
}
