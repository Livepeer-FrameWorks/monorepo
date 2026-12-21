package clients

import (
	"context"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type refusalObserverKey struct{}

// RefusalObserver remembers whether a service refused one of the unary calls
// made under its context. A caller that rewrites a service's PermissionDenied
// or NotFound into its own error type still learns the original answer here.
type RefusalObserver struct {
	mu   sync.Mutex
	code codes.Code
}

// WithRefusalObserver returns a context whose unary client calls report
// PermissionDenied and NotFound answers to the returned observer.
func WithRefusalObserver(ctx context.Context) (context.Context, *RefusalObserver) {
	o := &RefusalObserver{}
	return context.WithValue(ctx, refusalObserverKey{}, o), o
}

// Code returns PermissionDenied when any call was refused with it, else
// NotFound when any call answered that, else OK.
func (o *RefusalObserver) Code() codes.Code {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.code
}

func observeRefusal(ctx context.Context, err error) {
	if err == nil {
		return
	}
	o, ok := ctx.Value(refusalObserverKey{}).(*RefusalObserver)
	if !ok {
		return
	}
	code := status.Code(err)
	if code != codes.PermissionDenied && code != codes.NotFound {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.code != codes.PermissionDenied {
		o.code = code
	}
}
