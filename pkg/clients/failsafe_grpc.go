package clients

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/failsafe-go/failsafe-go"
	"github.com/failsafe-go/failsafe-go/circuitbreaker"
	"github.com/failsafe-go/failsafe-go/retrypolicy"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// gRPC retry defaults
const (
	defaultMaxRetries   = 3
	defaultBaseDelay    = 100 * time.Millisecond
	defaultMaxDelay     = 5 * time.Second
	defaultJitterFactor = 0.25 // 25% jitter per AWS/gRPC best practices
)

// isRetryableGRPCError determines if a gRPC error should be retried.
// Retries transient/infrastructure errors only; never retries client or logic errors.
func isRetryableGRPCError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || isCallerDeadline(err) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	st, ok := status.FromError(err)
	if !ok {
		return true
	}

	switch st.Code() {
	case codes.DeadlineExceeded:
		return true
	case codes.Unavailable:
		return isTransportUnavailableMessage(st.Message())
	default:
		return false
	}
}

// isCircuitBreakerFailure determines if a gRPC error should count against the
// client-side service breaker. The breaker protects callers from an unreachable
// downstream service, not from a healthy service returning a domain error or
// propagating one of its own dependencies. An expiry of a deadline the caller
// shortened below the client's RPC timeout says the caller's budget ran out,
// not that the service failed to answer in time.
func isCircuitBreakerFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || isCallerDeadline(err) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	st, ok := status.FromError(err)
	if !ok {
		return true
	}

	switch st.Code() {
	case codes.DeadlineExceeded:
		return true
	case codes.Unavailable:
		return isTransportUnavailableMessage(st.Message())
	default:
		return false
	}
}

func isTransportUnavailableMessage(message string) bool {
	msg := strings.ToLower(message)
	for _, marker := range []string{
		"connection error",
		"connection refused",
		"connection reset",
		"client connection is closing",
		"transport is closing",
		"transport: error",
		"name resolver error",
		"no such host",
		"broken pipe",
		"eof",
		"keepalive ping failed",
		"server preface",
		"connect:",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// callerDeadlineError marks a deadline expiry on a call whose deadline the
// caller set shorter than the client's RPC timeout.
type callerDeadlineError struct{ err error }

func (e *callerDeadlineError) Error() string { return e.err.Error() }
func (e *callerDeadlineError) Unwrap() error { return e.err }

func isCallerDeadline(err error) bool {
	var marked *callerDeadlineError
	return errors.As(err, &marked)
}

func isDeadlineError(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded
}

// FailsafeOption configures a failsafe unary interceptor.
type FailsafeOption func(*failsafeOptions)

type failsafeOptions struct {
	rpcTimeout time.Duration
}

// WithRPCTimeout gives the interceptor the client's configured per-call
// timeout. A deadline expiry counts against the breaker only when the call
// was given (nearly) that whole timeout.
func WithRPCTimeout(timeout time.Duration) FailsafeOption {
	return func(o *failsafeOptions) { o.rpcTimeout = timeout }
}

type rpcTimeoutKey struct{}

// WithCallRPCTimeout states the full per-call timeout a wrapper grants calls
// made with ctx, for wrappers whose own timeout differs from the connection's.
func WithCallRPCTimeout(ctx context.Context, timeout time.Duration) context.Context {
	return context.WithValue(ctx, rpcTimeoutKey{}, timeout)
}

// callerShortenedDeadline reports whether ctx's deadline leaves less than 95%
// of the configured RPC timeout. The margin absorbs the time between a client
// method setting its own timeout and the call reaching this interceptor.
func callerShortenedDeadline(ctx context.Context, configured time.Duration) bool {
	if marked, ok := ctx.Value(rpcTimeoutKey{}).(time.Duration); ok && marked > 0 {
		configured = marked
	}
	if configured <= 0 {
		return false
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return false
	}
	return time.Until(deadline) < configured-configured/20
}

func markCallerDeadline(err error, shortened bool) error {
	if shortened && err != nil && isDeadlineError(err) {
		return &callerDeadlineError{err: err}
	}
	return err
}

func unmarkCallerDeadline(err error) error {
	var marked *callerDeadlineError
	if errors.As(err, &marked) {
		return marked.err
	}
	return err
}

type singleAttemptKey struct{}

// WithSingleAttempt marks unary calls made with ctx to run once, without
// retries and without waiting for the connection to become ready: an
// unreachable service answers Unavailable at once instead of holding the
// caller until its deadline. The circuit breaker still applies. Callers on a
// request path that has its own fallback for an unreachable service use it.
func WithSingleAttempt(ctx context.Context) context.Context {
	return context.WithValue(ctx, singleAttemptKey{}, true)
}

// IsSingleAttempt reports whether ctx was marked by WithSingleAttempt.
func IsSingleAttempt(ctx context.Context) bool {
	marked, ok := ctx.Value(singleAttemptKey{}).(bool)
	return ok && marked
}

// newGRPCRetryPolicy creates a retry policy for gRPC calls with sensible defaults.
func newGRPCRetryPolicy() retrypolicy.RetryPolicy[any] {
	return retrypolicy.NewBuilder[any]().
		WithBackoff(defaultBaseDelay, defaultMaxDelay).
		WithMaxRetries(defaultMaxRetries).
		WithJitterFactor(defaultJitterFactor).
		HandleIf(func(_ any, err error) bool {
			return isRetryableGRPCError(err)
		}).
		Build()
}

// newGRPCCircuitBreaker creates a named circuit breaker with Prometheus metrics.
func newGRPCCircuitBreaker(name string, logger logging.Logger) circuitbreaker.CircuitBreaker[any] {
	cfg := DefaultCircuitBreakerConfig()
	cfg.Name = name
	cfg.Logger = logger
	cfg.OnStateChange = CircuitBreakerMetricsCallback(name)
	return NewGRPCCircuitBreaker[any](cfg)
}

// NewGRPCCircuitBreaker creates a circuit breaker for gRPC calls from config.
func NewGRPCCircuitBreaker[T any](cfg CircuitBreakerConfig) circuitbreaker.CircuitBreaker[T] {
	if cfg.Timeout == 0 {
		cfg.Timeout = 15 * time.Second
	}
	if cfg.FailureRatio == 0 {
		cfg.FailureRatio = 0.5
	}
	if cfg.MinRequests == 0 {
		cfg.MinRequests = 10
	}
	if cfg.MaxRequests == 0 {
		cfg.MaxRequests = 1
	}

	failureThreshold := uint(float64(cfg.MinRequests) * cfg.FailureRatio)
	if failureThreshold < 1 {
		failureThreshold = 1
	}

	builder := circuitbreaker.NewBuilder[T]().
		WithFailureThresholdRatio(failureThreshold, uint(cfg.MinRequests)).
		WithDelay(cfg.Timeout).
		WithSuccessThreshold(uint(cfg.MaxRequests)).
		HandleIf(func(_ T, err error) bool {
			return isCircuitBreakerFailure(err)
		})

	if cfg.OnStateChange != nil || cfg.Logger != nil {
		builder = builder.OnStateChanged(func(event circuitbreaker.StateChangedEvent) {
			fromState := convertState(event.OldState)
			toState := convertState(event.NewState)

			if cfg.Logger != nil {
				cfg.Logger.WithFields(logging.Fields{
					"circuit_breaker": cfg.Name,
					"from_state":      fromState.String(),
					"to_state":        toState.String(),
				}).Warn("gRPC circuit breaker state change")
			}

			if cfg.OnStateChange != nil {
				cfg.OnStateChange(cfg.Name, fromState, toState)
			}
		})
	}

	return builder.Build()
}

// FailsafeUnaryInterceptor returns a gRPC unary client interceptor with retry + circuit breaker.
//
// We deliberately avoid failsafegrpc.NewUnaryClientInterceptor here because it
// mutates a captured executor variable across calls (executor = executor.WithContext(mergedCtx)).
// When a call's context is later canceled, MergeContexts on the next call produces an
// immediately-canceled context, making ALL subsequent RPCs on that connection fail with
// "context canceled". This was introduced by the fix for failsafe-go#122 (v0.9.2) and is
// still present as of v0.9.6. Safe to revisit if failsafe-go fixes the stale-context issue.
func FailsafeUnaryInterceptor(serviceName string, logger logging.Logger, options ...FailsafeOption) grpc.UnaryClientInterceptor {
	return FailsafeUnaryInterceptorWithMethodIsolation(serviceName, nil, logger, options...)
}

type grpcUnaryFailsafePolicy struct {
	name  string
	retry retrypolicy.RetryPolicy[any]
	cb    circuitbreaker.CircuitBreaker[any]
}

func newGRPCUnaryFailsafePolicy(name string, logger logging.Logger) grpcUnaryFailsafePolicy {
	return grpcUnaryFailsafePolicy{
		name:  name,
		retry: newGRPCRetryPolicy(),
		cb:    newGRPCCircuitBreaker(name, logger),
	}
}

// FailsafeUnaryInterceptorWithMethodIsolation returns a unary interceptor whose
// listed methods use independent retry and circuit-breaker state. This prevents
// an asynchronous delivery path from opening the breaker used by synchronous
// request paths on the same gRPC connection.
func FailsafeUnaryInterceptorWithMethodIsolation(serviceName string, isolatedMethods map[string]string, logger logging.Logger, options ...FailsafeOption) grpc.UnaryClientInterceptor {
	var config failsafeOptions
	for _, option := range options {
		option(&config)
	}
	defaultPolicy := newGRPCUnaryFailsafePolicy(serviceName, logger)
	methodPolicies := make(map[string]grpcUnaryFailsafePolicy, len(isolatedMethods))
	for method, policyName := range isolatedMethods {
		methodPolicies[method] = newGRPCUnaryFailsafePolicy(policyName, logger)
	}

	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) (callErr error) {
		defer func() { recordCallOutcome(ctx, callErr) }()
		ctx = grpcutil.WithOutgoingRequestID(ctx)
		policy := grpcUnaryPolicyForMethod(defaultPolicy, methodPolicies, method)
		shortened := callerShortenedDeadline(ctx, config.rpcTimeout)
		if IsSingleAttempt(ctx) {
			// Appended last, so it overrides a connection's default WaitForReady(true).
			opts = append(opts, grpc.WaitForReady(false))
			_, err := failsafe.With[any](policy.cb).WithContext(ctx).Get(func() (any, error) {
				return nil, markCallerDeadline(invoker(ctx, method, req, reply, cc, opts...), shortened)
			})
			observeRefusal(ctx, err)
			return normalizeCircuitBreakerError(unmarkCallerDeadline(err), policy.name)
		}
		_, err := failsafe.With[any](policy.retry, policy.cb).WithContext(ctx).GetWithExecution(func(exec failsafe.Execution[any]) (any, error) {
			return nil, markCallerDeadline(invoker(exec.Context(), method, req, reply, cc, opts...), shortened)
		})
		observeRefusal(ctx, err)
		return normalizeCircuitBreakerError(unmarkCallerDeadline(err), policy.name)
	}
}

func grpcUnaryPolicyForMethod(defaultPolicy grpcUnaryFailsafePolicy, methodPolicies map[string]grpcUnaryFailsafePolicy, method string) grpcUnaryFailsafePolicy {
	if isolated, ok := methodPolicies[method]; ok {
		return isolated
	}
	return defaultPolicy
}

func normalizeCircuitBreakerError(err error, serviceName string) error {
	if errors.Is(err, circuitbreaker.ErrOpen) {
		return status.Errorf(codes.Unavailable, "circuit breaker open: %s", serviceName)
	}
	return err
}

// FailsafeStreamInterceptor returns a gRPC stream client interceptor with circuit breaker.
// Checks CB state before stream creation and records failures from stream establishment.
func FailsafeStreamInterceptor(serviceName string, logger logging.Logger) grpc.StreamClientInterceptor {
	cb := newGRPCCircuitBreaker(serviceName+"-stream", logger)
	return func(
		ctx context.Context,
		desc *grpc.StreamDesc,
		cc *grpc.ClientConn,
		method string,
		streamer grpc.Streamer,
		opts ...grpc.CallOption,
	) (grpc.ClientStream, error) {
		if cb.IsOpen() {
			return nil, status.Errorf(codes.Unavailable, "circuit breaker open: %s", serviceName)
		}

		stream, err := streamer(ctx, desc, cc, method, opts...)
		if err != nil && isCircuitBreakerFailure(err) {
			cb.RecordFailure()
		} else if err == nil {
			cb.RecordSuccess()
		}
		return stream, err
	}
}
