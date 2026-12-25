package resolvers

import (
	"context"
	"errors"
	"time"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/demo"
	"frameworks/api_gateway/internal/livepeernetwork"
	"frameworks/api_gateway/internal/middleware"
	"frameworks/api_gateway/internal/publicnetwork"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/vektah/gqlparser/v2/gqlerror"
)

// DoNetworkSummary serves the public platform summary. Every caller shares
// the service's caches, so the visitor's identity never reaches a load.
func (r *Resolver) DoNetworkSummary(ctx context.Context, window *model.NetworkSummaryWindow) (*model.PublicNetworkSummary, error) {
	selected := model.NetworkSummaryWindowLast24h
	if window != nil {
		selected = *window
	}
	if !selected.IsValid() {
		return nil, middleware.InvalidInput("unknown window %q", selected)
	}
	if middleware.IsDemoMode(ctx) {
		return demo.GeneratePublicNetworkSummary(selected), nil
	}
	summary, err := r.publicNetwork().Summary(ctx, selected)
	if errors.Is(err, publicnetwork.ErrUnknownWindow) {
		return nil, middleware.InvalidInput("unknown window %q", selected)
	}
	if err != nil {
		r.Logger.WithError(err).WithFields(logging.Fields{"window": selected, "request_id": ctxkeys.GetRequestID(ctx)}).Warn("Public network summary unavailable")
		return nil, &gqlerror.Error{Message: "network summary temporarily unavailable", Extensions: map[string]any{"code": "UNAVAILABLE", "request_id": ctxkeys.GetRequestID(ctx)}}
	}
	return summary, nil
}

// LivepeerNetworkArgs are the arguments livepeerNetwork and
// livepeerNetworkDiagnostics share.
type LivepeerNetworkArgs struct {
	Region          *string
	Start, End      *time.Time
	IncludeInactive *bool
	Interval        *model.LivepeerNetworkInterval
	Resource, IP    *string
}

func (a LivepeerNetworkArgs) query() livepeernetwork.Query {
	value := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	return livepeernetwork.Query{
		Region:          value(a.Region),
		Start:           a.Start,
		End:             a.End,
		IncludeInactive: a.IncludeInactive != nil && *a.IncludeInactive,
		Interval:        livepeernetwork.Interval(a.Interval),
		Resource:        value(a.Resource),
		IP:              value(a.IP),
	}
}

// DoLivepeerNetwork serves the public Livepeer network observations.
// Orchestrator data is real network state with no demo representation.
func (r *Resolver) DoLivepeerNetwork(ctx context.Context, args LivepeerNetworkArgs) (*model.LivepeerNetwork, error) {
	if middleware.IsDemoMode(ctx) {
		return nil, errDemoUnavailable("Livepeer network data")
	}
	return r.LivepeerNetwork.Public(ctx, args.query())
}

// DoLivepeerNetworkDiagnostics serves the operator view after the
// platform_operator check, which is audit-logged either way.
func (r *Resolver) DoLivepeerNetworkDiagnostics(ctx context.Context, args LivepeerNetworkArgs) (*model.LivepeerNetworkDiagnostics, error) {
	if err := r.platformGate(ctx, "network_diagnostics", ""); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		return nil, errDemoUnavailable("Livepeer network diagnostics")
	}
	return r.LivepeerNetwork.Diagnostics(ctx, args.query())
}
