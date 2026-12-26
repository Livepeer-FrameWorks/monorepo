package federation

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/placement"
	placementpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_placement"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type viewerSourceReaderFunc func(context.Context, balancer.PlacementAuthority) (string, time.Time, error)

func (fn viewerSourceReaderFunc) ResolveSourceGeneration(ctx context.Context, authority balancer.PlacementAuthority) (string, time.Time, error) {
	return fn(ctx, authority)
}

func TestViewerPlacementResolverRevalidatesAuthorityAndSource(t *testing.T) {
	for _, change := range []string{"none", "shorter-source", "first-source-expiry", "authority-version", "authority-renewal", "playback", "authority", "authority-keeps-changing", "observation-authority", "generation", "expired-source", "source-error", "cancelled"} {
		t.Run(change, func(t *testing.T) {
			f := newDiscoveryFixture(t)
			f.now = time.Now()
			f.pair.Tenant.ValidUntil = f.now.Add(time.Minute)
			f.pair.Object.ValidUntil = f.now.Add(20 * time.Second)
			f.pair.Object.Authority.PlaybackId = "public"
			f.inventory.ObservedAt = timestamppb.New(f.now)
			f.paths.ObservedAt, f.paths.ExpiresAt = f.now, f.now.Add(15*time.Second)
			location := &placement.Coordinates{Latitude: 40.7, Longitude: -74}
			for i := range f.snapshot.Nodes {
				f.snapshot.Nodes[i].MetricsObservedAt = f.now
				f.snapshot.Nodes[i].LastHeartbeat = f.now
				f.snapshot.Nodes[i].OutputsObservedAt = f.now
			}
			f.discovery.Paths = placementPathReaderFunc(func(_ context.Context, _ balancer.PlacementAuthority, req *placementpb.CandidateQuery, _ *state.BalancerSnapshot) (PlacementPathObservation, error) {
				if req.GetProtocol() != "hls" || req.GetSourceGeneration() != "source-generation" || req.GetClientLocation().GetLatitude() != location.Latitude || req.GetClientLocation().GetLongitude() != location.Longitude {
					t.Error("viewer protocol, source or original location lost during discovery")
				}
				return f.paths, nil
			})
			sourceCalls, preparations := 0, 0
			sourceUntil := f.now.Add(10 * time.Second)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			advancedDuringObservation := false
			rpc := placementRPCFixture{query: func(ctx context.Context, query *placementpb.CandidateQuery) (*placementpb.CandidateObservation, error) {
				if change == "observation-authority" && !advancedDuringObservation {
					advancedDuringObservation = true
					f.pair.Tenant.Authority.MediaPlacement.Revision++
					f.pair.Object.Authority.PlacementTenantRevision++
				}
				return f.discovery.QueryPlacementCandidates(ctx, query)
			}, prepare: func(_ context.Context, req *placementpb.PreparePlacementRequest) (*placementpb.Preparation, error) {
				preparations++
				if change == "authority-version" || change == "authority" || change == "authority-renewal" || change == "authority-keeps-changing" {
					f.pair.Object.Version++
				}
				// A renewal re-signs the same facts with a later lifetime.
				if change == "authority-renewal" {
					f.pair.Tenant.Version++
					f.pair.Tenant.ValidUntil = f.pair.Tenant.ValidUntil.Add(time.Minute)
					f.pair.Object.ValidUntil = f.pair.Object.ValidUntil.Add(time.Minute)
				}
				if change == "authority" {
					f.pair.Tenant.Authority.EffectiveClusterGrants[0].OwnerTenantId = "another-owner"
				}
				if change == "authority-keeps-changing" {
					f.pair.Tenant.Authority.EffectiveClusterGrants[0].OwnerTenantId = fmt.Sprintf("owner-%d", preparations)
				}
				if change == "cancelled" {
					cancel()
				}
				return preparationWireResponse(req), nil
			}}
			resolver := ViewerPlacementResolver{Authority: f.discovery.Authority,
				Router: (PlacementTransport{LocalCellID: "us-cell", Local: rpc}).Router(),
				Source: viewerSourceReaderFunc(func(ctx context.Context, authority balancer.PlacementAuthority) (string, time.Time, error) {
					sourceCalls++
					if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 5*time.Second || authority.InternalName != "internal" {
						t.Error("source read lost total deadline or signed identity")
					}
					if sourceCalls == 2 {
						switch change {
						case "shorter-source":
							sourceUntil = f.now.Add(5 * time.Second)
						case "first-source-expiry":
							return "source-generation", f.now.Add(19 * time.Second), nil
						case "generation":
							return "replacement", sourceUntil, nil
						case "expired-source":
							return "source-generation", f.now.Add(-time.Second), nil
						case "source-error":
							return "", time.Time{}, errors.New("source owner unavailable")
						}
					}
					return "source-generation", sourceUntil, nil
				})}
			if change == "playback" {
				f.pair.Object.Authority.PlaybackId = "different"
			}
			got, err := resolver.PrepareViewer(ctx, control.ViewerPlacementRequest{TenantID: "tenant", StreamID: "stream", InternalName: "internal", PlaybackID: "public", Protocol: "hls", Location: location})
			switch change {
			case "observation-authority":
				if err != nil || got.NodeID == "" || preparations != 1 || sourceCalls != 3 {
					t.Fatalf("observation failed during policy rollout: %+v, %v, source=%d prepare=%d; want routing under the new authority", got, err, sourceCalls, preparations)
				}
			// A version advance that changes no decision fact keeps the route.
			case "none", "shorter-source", "first-source-expiry", "authority-version", "authority-renewal":
				if err != nil || got.ClusterID != "us" || got.NodeID == "" || !got.ExpiresAt.Equal(sourceUntil) || sourceCalls != 2 || preparations != 1 {
					t.Fatalf("prepared destination: %+v, %v, source=%d prepare=%d", got, err, sourceCalls, preparations)
				}
			// Authority that changed a decision fact while the route was made is
			// routed again under the newer authority instead of refusing the viewer.
			case "authority":
				if err != nil || got.ClusterID != "us" || got.NodeID == "" || preparations != 2 {
					t.Fatalf("authority changed once during routing: %+v, %v, prepare=%d; want the viewer routed again under the newer authority", got, err, preparations)
				}
			case "authority-keeps-changing":
				if !errors.Is(err, ErrPlacementAuthorityChanged) || got.Endpoint != "" || preparations != placementAuthorityRounds {
					t.Fatalf("authority changing on every round: %+v, %v, prepare=%d", got, err, preparations)
				}
			default:
				if err == nil || got.Endpoint != "" {
					t.Fatalf("changed authority/source returned a destination: %+v, %v", got, err)
				}
				if change == "playback" && (sourceCalls != 0 || preparations != 0) {
					t.Fatal("foreign playback identity reached source preparation")
				}
			}
		})
	}
}

// A publisher that ends while its viewer is routed fails whichever step reads
// the source next. The viewer must learn the stream is offline or starting, not
// that routing failed; a refusal and a source that is still there keep the
// routing error.
func TestViewerPlacementResolverReportsSourceLostDuringRouting(t *testing.T) {
	stepErr := status.Error(codes.FailedPrecondition, "current publisher generation is unavailable")
	for name, source := range map[string]error{
		"ended": control.ErrLiveSourceOffline, "restarting": control.ErrLiveSourceStarting,
		"still there": nil, "source read failed": errors.New("registry unavailable"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newDiscoveryFixture(t)
			f.pair.Tenant.ValidUntil, f.pair.Object.ValidUntil = time.Now().Add(time.Minute), time.Now().Add(time.Minute)
			f.pair.Object.Authority.PlaybackId = "public"
			reads := 0
			resolver := ViewerPlacementResolver{Authority: f.discovery.Authority,
				Router: balancer.PlacementRouter{
					Observe: func(context.Context, balancer.PlacementCell, balancer.PlacementRouteRequest) (balancer.PlacementCellObservation, error) {
						return balancer.PlacementCellObservation{}, stepErr
					},
					Prepare: func(context.Context, balancer.PlacementCell, balancer.PlacementPreparationRequest) (balancer.PlacementPreparationResult, error) {
						return balancer.PlacementPreparationResult{}, stepErr
					}},
				Source: viewerSourceReaderFunc(func(context.Context, balancer.PlacementAuthority) (string, time.Time, error) {
					if reads++; reads > 1 && source != nil {
						return "", time.Time{}, source
					}
					return "source-generation", time.Now().Add(10 * time.Second), nil
				})}
			_, err := resolver.PrepareViewer(t.Context(), control.ViewerPlacementRequest{TenantID: "tenant", StreamID: "stream", InternalName: "internal", PlaybackID: "public", Protocol: "hls"})
			for _, state := range []error{control.ErrLiveSourceOffline, control.ErrLiveSourceStarting} {
				if err == nil || errors.Is(err, state) != errors.Is(source, state) {
					t.Fatalf("source lost during routing = %v with source state %v", err, source)
				}
			}
		})
	}
}

func TestSourceStateErrorKeepsRefusals(t *testing.T) {
	offline := viewerSourceReaderFunc(func(context.Context, balancer.PlacementAuthority) (string, time.Time, error) {
		return "", time.Time{}, control.ErrLiveSourceOffline
	})
	for _, refusal := range []error{status.Error(codes.PermissionDenied, "destination denied"), balancer.ErrPlacementAuthorityDenied, ErrProtocolNotOffered} {
		if err := SourceStateError(t.Context(), offline, balancer.PlacementAuthority{}, refusal); !errors.Is(err, refusal) || errors.Is(err, control.ErrLiveSourceOffline) {
			t.Fatalf("refusal %v was answered as %v", refusal, err)
		}
	}
	cause := &NoSourcePathError{ClusterID: "us", NodeID: "edge"}
	if err := SourceStateError(t.Context(), offline, balancer.PlacementAuthority{}, cause); !errors.Is(err, control.ErrLiveSourceOffline) || !errors.Is(err, cause) {
		t.Fatalf("lost source = %v, want offline that still wraps the missing path", err)
	}
}
