package errors

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/vektah/gqlparser/v2/gqlerror"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// publicError is an error whose text is for the log and whose message is for
// the caller.
type publicError struct {
	message string
	cause   error
}

func (e *publicError) Error() string { return e.message + ": " + e.cause.Error() }
func (e *publicError) Unwrap() error { return e.cause }

// WithPublicMessage hides cause from PublicMessage, which shows message
// instead. The result keeps cause's classification and full log text.
func WithPublicMessage(message string, cause error) error {
	return &publicError{message: message, cause: cause}
}

// PublicMessage is what a caller may read of err: the text this service or the
// service it called wrote for the caller. A platform fault is named by its kind
// only, and the text of a network, database, encoding or other library error
// inside err is left out.
func PublicMessage(err error) string {
	if err == nil {
		return defaultPublicMessage
	}
	if message, _, ok := PublicGRPCError(err); ok {
		return message
	}
	if message := publicText(err); message != "" {
		return message
	}
	return messageForCode(codes.Internal)
}

func publicText(err error) string {
	switch typed := err.(type) { //nolint:errorlint // publicText follows the chain itself
	case *publicError:
		return typed.message
	case *gqlerror.Error:
		if typed.Err != nil {
			return publicText(typed.Err)
		}
		return typed.Message
	case interface{ GRPCStatus() *status.Status }:
		return statusText(typed.GRPCStatus())
	case interface{ Unwrap() []error }:
		return replaceCauses(err.Error(), typed.Unwrap())
	}
	if !writtenHere(err) {
		return ""
	}
	if cause := errors.Unwrap(err); cause != nil {
		return replaceCauses(err.Error(), []error{cause})
	}
	return err.Error()
}

// replaceCauses puts the public text of each cause where its full text is.
func replaceCauses(text string, causes []error) string {
	for _, cause := range causes {
		if cause == nil || cause.Error() == "" {
			continue
		}
		public := publicText(cause)
		if public == "" {
			text = strings.Replace(text, ": "+cause.Error(), "", 1)
		}
		text = strings.Replace(text, cause.Error(), public, 1)
	}
	return strings.TrimSpace(text)
}

// statusText is the reason a service wrote for its caller, or else the kind of
// the failure.
func statusText(st *status.Status) string {
	if reason := statusReason(st); reason != "" {
		return reason
	}
	return messageForCode(presentedCode(st))
}

// statusReason is the reason a service wrote for its caller, or "" when st is
// a platform fault, has no reason, or its text shows platform internals. The
// codes are the ones grpcutil.SanitizeError passes on.
func statusReason(st *status.Status) string {
	switch presentedCode(st) {
	case codes.InvalidArgument, codes.NotFound, codes.AlreadyExists, codes.FailedPrecondition,
		codes.ResourceExhausted, codes.Aborted, codes.OutOfRange:
		if message := strings.TrimSpace(st.Message()); !platformInternals.MatchString(message) {
			return message
		}
	}
	return ""
}

// platformInternals matches what a service puts in a refusal when it adds the
// text of a failed call of its own: an error of another service, the network
// or the database, a network address, or the name of a service or data store.
var platformInternals = regexp.MustCompile(`(?i)rpc error:|\b(sql|pq|x509|tls):|sqlstate|\bdial (tcp|udp)|\blookup \S+:|` +
	`connection (refused|reset)|no such host|i/o timeout|context (deadline exceeded|canceled)|` +
	`\b\d{1,3}(\.\d{1,3}){3}\b|\[[0-9a-f:]*:[0-9a-f:]*\]|\.internal\b|` +
	`\b(quartermaster|purser|commodore|foghorn|helmsman|periscope|decklog|signalman|navigator|privateer|lookout|bosun|deckhand|` +
	`yugabyte(db)?|postgres(ql)?|clickhouse|kafka|redis)\b`)

// writtenHere reports whether err's text comes from FrameWorks code, or from a
// parser that only describes the caller's own request.
func writtenHere(err error) bool {
	switch err.(type) { //nolint:errorlint // only err itself is asked about, not its causes
	case *time.ParseError, *strconv.NumError:
		return true
	}
	kind := reflect.TypeOf(err)
	if kind.Kind() == reflect.Pointer {
		kind = kind.Elem()
	}
	path := kind.PkgPath()
	return path == "errors" || path == "fmt" ||
		strings.HasPrefix(path, "github.com/99designs/gqlgen/") || strings.HasPrefix(path, "frameworks/") || strings.HasPrefix(path, "github.com/Livepeer-FrameWorks/")
}

// Reference is the request ID to show with err so support can find its log
// line, or "" when err is the caller's to correct.
func Reference(ctx context.Context, err error) string {
	if err == nil || clientFault(err) {
		return ""
	}
	return ctxkeys.GetRequestID(ctx)
}

// WithReference appends reference to message.
func WithReference(message, reference string) string {
	if reference == "" {
		return message
	}
	return fmt.Sprintf("%s (reference: %s)", message, reference)
}

// Report logs an error that a handler answers itself instead of returning, and
// gives the text of that answer.
func Report(ctx context.Context, logger logging.Logger, err error, operation string) string {
	logger.WithError(err).WithFields(logging.Fields{
		"request_id": ctxkeys.GetRequestID(ctx), "tenant_id": ctxkeys.GetTenantID(ctx),
	}).Log(LogLevel(err), operation)
	return WithReference(operation+": "+PublicMessage(err), Reference(ctx, err))
}
