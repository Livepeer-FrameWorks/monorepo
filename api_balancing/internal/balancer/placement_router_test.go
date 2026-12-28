package balancer

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/placement"
)

func placementRouteFixture() (PlacementRouteRequest, PlacementRouter, map[string]PlacementCellObservation) {
	now := time.Unix(1800000000, 0)
	req := PlacementRouteRequest{
		TenantID: "tenant", ObjectID: "stream", InternalName: "internal-stream", SourceGeneration: "source-1", Verb: placement.Serve, Protocol: "hls",
		Location: &placement.Coordinates{Latitude: 40.7, Longitude: -74}, PolicyRevision: 7, ParentRevision: 3,
		Cells: []PlacementCell{{ID: "eu-cell", ClusterIDs: []string{"eu"}}, {ID: "us-cell", ClusterIDs: []string{"us"}}},
	}
	observations := map[string]PlacementCellObservation{}
	for _, cell := range req.Cells {
		candidate := placement.Candidate{
			TenantID: req.TenantID, NodeID: cell.ID + "-node", ClusterID: cell.ClusterIDs[0], OwnerTenantID: "tenant",
			AllowedVerbs: []placement.Verb{placement.Serve, placement.Ingest}, ObservedAt: now.Add(-time.Second), ExpiresAt: now.Add(20 * time.Second),
			Capacity: placement.CapacityAvailable, CPUPercent: 20, RAMMax: 1000, RAMUsed: 100, BWLimit: 1000, BWAvailable: 900,
			Presence: placement.Present, Location: &placement.Coordinates{Latitude: 52, Longitude: 5},
		}
		if cell.ID == "us-cell" {
			candidate.Location = req.Location
			candidate.Presence, candidate.SourceFeasible = placement.Absent, true
		}
		observations[cell.ID] = PlacementCellObservation{Candidates: []placement.Candidate{candidate}, Complete: true, ObservedAt: now, ExpiresAt: now.Add(20 * time.Second)}
	}
	router := PlacementRouter{
		Now: func() time.Time { return now },
		Observe: func(_ context.Context, cell PlacementCell, _ PlacementRouteRequest) (PlacementCellObservation, error) {
			return observations[cell.ID], nil
		},
		Prepare: func(_ context.Context, _ PlacementCell, preparation PlacementPreparationRequest) (PlacementPreparationResult, error) {
			return matchingPreparation(preparation, now), nil
		},
	}
	return req, router, observations
}

func matchingPreparation(req PlacementPreparationRequest, now time.Time) PlacementPreparationResult {
	expiresAt := now.Add(20 * time.Second)
	if req.ExpiresAt.Before(expiresAt) {
		expiresAt = req.ExpiresAt
	}
	return PlacementPreparationResult{
		Outcome: PlacementAccepted, TenantID: req.Route.TenantID, ObjectID: req.Route.ObjectID, SourceGeneration: req.Route.SourceGeneration,
		ClusterID: req.Choice.ClusterID, NodeID: req.Choice.NodeID, Protocol: req.Route.Protocol, PolicyRevision: req.Route.PolicyRevision,
		ParentRevision: req.Route.ParentRevision, AttemptID: req.AttemptID, ExpiresAt: expiresAt, Endpoint: "https://" + req.Choice.NodeID + "/hls/stream/index.m3u8",
		PolicyDigest: req.Route.PolicyDigest,
		Ready:        !req.Choice.RequiresPull,
	}
}

func TestPlacementRouterBoundsAttemptAtMillisecondIssuance(t *testing.T) {
	req, router, observations := placementRouteFixture()
	now := router.Now().Add(999999 * time.Nanosecond)
	router.Now = func() time.Time { return now }
	for cell, observation := range observations {
		observation.ObservedAt, observation.ExpiresAt = now, now.Add(placement.PreparationLifetime)
		for i := range observation.Candidates {
			observation.Candidates[i].ObservedAt = now
			observation.Candidates[i].ExpiresAt = observation.ExpiresAt
		}
		observations[cell] = observation
	}
	called := false
	router.Prepare = func(_ context.Context, _ PlacementCell, attempt PlacementPreparationRequest) (PlacementPreparationResult, error) {
		called = true
		issued, err := placement.PreparationIssuedAt(attempt.AttemptID)
		if err != nil || !attempt.ExpiresAt.Equal(issued.Add(placement.PreparationLifetime)) {
			t.Fatalf("submillisecond observation extended attempt lifetime: %v, %v, %v", issued, attempt.ExpiresAt, err)
		}
		return matchingPreparation(attempt, now), nil
	}
	if _, err := router.Route(context.Background(), req); err != nil || !called {
		t.Fatalf("fresh maximum-lifetime decision rejected: %v", err)
	}
}

func TestPlacementRouterUSViewerPreparesColdUSNodeIndependentOfCellOrder(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		req, router, _ := placementRouteFixture()
		if reverse {
			slices.Reverse(req.Cells)
		}
		var preparedCell string
		prepare := router.Prepare
		router.Prepare = func(ctx context.Context, cell PlacementCell, p PlacementPreparationRequest) (PlacementPreparationResult, error) {
			preparedCell = cell.ID
			return prepare(ctx, cell, p)
		}
		result, err := router.Route(context.Background(), req)
		if err != nil || result.Preparation.NodeID != "us-cell-node" || preparedCell != "us-cell" || result.Preparation.Ready || !result.Decision.Choices[0].RequiresPull {
			t.Fatalf("coordinator order changed viewer destination: %+v, %v", result, err)
		}
	}
}

func TestPlacementRouterPreparationDeadlineUsesDecisionEvidence(t *testing.T) {
	req, router, observations := placementRouteFixture()
	now := router.Now()
	eu := observations["eu-cell"]
	eu.ExpiresAt = now.Add(20 * time.Millisecond)
	observations["eu-cell"] = eu
	router.Prepare = func(ctx context.Context, _ PlacementCell, p PlacementPreparationRequest) (PlacementPreparationResult, error) {
		if !p.ExpiresAt.Equal(eu.ExpiresAt) {
			t.Fatalf("decision deadline was not carried to destination: %v", p.ExpiresAt)
		}
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 20*time.Millisecond {
			t.Fatal("preparation context outlives shortest evidence")
		}
		<-ctx.Done()
		return matchingPreparation(p, now), nil
	}
	if got, err := router.Route(context.Background(), req); !errors.Is(err, context.DeadlineExceeded) || got.Preparation.Endpoint != "" {
		t.Fatalf("late success escaped expired context: %+v, %v", got, err)
	}
}

func TestPlacementRouterEmptyPoolRequiresFreshCompleteness(t *testing.T) {
	for _, stamp := range []string{"fresh", "expired", "missing", "future", "unbounded"} {
		t.Run(stamp, func(t *testing.T) {
			req, router, observations := placementRouteFixture()
			req.Policy = &placement.Policy{SchemaVersion: placement.SchemaVersion, Groups: []placement.Group{
				{ID: "own", Match: placement.Selector{ClusterIDs: []string{"us"}}, Spillover: placement.CapacityOnly},
				{ID: "fallback", Match: placement.Selector{ClusterIDs: []string{"eu"}}},
			}}
			empty := observations["us-cell"]
			empty.Candidates = nil
			switch stamp {
			case "expired":
				empty.ExpiresAt = router.Now()
			case "missing":
				empty.ObservedAt = time.Time{}
			case "future":
				empty.ObservedAt = router.Now().Add(time.Second)
			case "unbounded":
				empty.ExpiresAt = router.Now().Add(time.Minute)
			}
			observations["us-cell"] = empty
			prepares := 0
			prepare := router.Prepare
			router.Prepare = func(ctx context.Context, cell PlacementCell, p PlacementPreparationRequest) (PlacementPreparationResult, error) {
				prepares++
				return prepare(ctx, cell, p)
			}
			got, err := router.Route(context.Background(), req)
			// A future stamp is peer clock skew on freshly fetched facts: it is
			// re-anchored to this router's clock and proves the pool empty.
			if stamp == "fresh" || stamp == "future" {
				if err != nil || got.Preparation.ClusterID != "eu" || prepares != 1 {
					t.Fatalf("fresh empty pool did not permit spill: %+v, %v", got, err)
				}
			} else if !errors.Is(err, ErrPlacementUnavailable) || got.Decision.Complete || prepares != 0 {
				t.Fatalf("invalid empty proof allowed spill: %+v, %v, prepares=%d", got, err, prepares)
			}
		})
	}
}

func TestPlacementRouterRechecksEmptyPoolExpiryAfterPreparation(t *testing.T) {
	for _, outcome := range []PlacementPreparationOutcome{PlacementAccepted, PlacementNodeUnavailable} {
		t.Run(string(outcome), func(t *testing.T) {
			req, router, observations := placementRouteFixture()
			now := router.Now()
			router.Now = func() time.Time { return now }
			req.Policy = &placement.Policy{SchemaVersion: placement.SchemaVersion, Groups: []placement.Group{
				{ID: "own", Match: placement.Selector{ClusterIDs: []string{"us"}}, Spillover: placement.CapacityOnly},
				{ID: "fallback", Match: placement.Selector{ClusterIDs: []string{"eu"}}},
			}}
			empty := observations["us-cell"]
			empty.Candidates, empty.ExpiresAt = nil, now.Add(time.Second)
			observations["us-cell"] = empty
			eu := observations["eu-cell"]
			second := eu.Candidates[0]
			second.NodeID = "eu-second"
			eu.Candidates = append(eu.Candidates, second)
			observations["eu-cell"] = eu
			prepares := 0
			router.Prepare = func(_ context.Context, _ PlacementCell, p PlacementPreparationRequest) (PlacementPreparationResult, error) {
				prepares++
				now = now.Add(2 * time.Second)
				result := matchingPreparation(p, now)
				result.Outcome = outcome
				return result, nil
			}
			got, err := router.Route(context.Background(), req)
			if !errors.Is(err, ErrPlacementPreparation) || prepares != 1 || got.Preparation.Endpoint != "" {
				t.Fatalf("expired completeness survived preparation: %+v, %v, prepares=%d", got, err, prepares)
			}
		})
	}
}

func TestPlacementRouterSpillsOnlyOnConfirmedCapacity(t *testing.T) {
	for _, outcome := range []PlacementPreparationOutcome{PlacementFull, PlacementNodeUnavailable, PlacementSourceUnavailable} {
		t.Run(string(outcome), func(t *testing.T) {
			req, router, _ := placementRouteFixture()
			req.Policy = &placement.Policy{SchemaVersion: placement.SchemaVersion, Groups: []placement.Group{
				{ID: "own", Match: placement.Selector{ClusterIDs: []string{"us"}}, Spillover: placement.CapacityOnly},
				{ID: "fallback", Match: placement.Selector{ClusterIDs: []string{"eu"}}},
			}}
			var attempts []string
			router.Prepare = func(_ context.Context, cell PlacementCell, p PlacementPreparationRequest) (PlacementPreparationResult, error) {
				attempts = append(attempts, cell.ID)
				result := matchingPreparation(p, router.Now())
				if cell.ID == "us-cell" {
					result.Outcome, result.Endpoint = outcome, ""
				}
				return result, nil
			}
			result, err := router.Route(context.Background(), req)
			if outcome == PlacementFull {
				if err != nil || result.Preparation.ClusterID != "eu" || len(attempts) != 2 {
					t.Fatalf("confirmed exhaustion did not spill: %+v %v %v", result, err, attempts)
				}
			} else if !errors.Is(err, ErrPlacementUnavailable) || len(attempts) != 1 {
				t.Fatalf("unavailable source/node became capacity spill: %+v %v %v", result, err, attempts)
			}
		})
	}
}

func TestPlacementRouterUnavailablePreferredCellIsNotEmpty(t *testing.T) {
	req, router, observations := placementRouteFixture()
	req.Policy = &placement.Policy{SchemaVersion: placement.SchemaVersion, Groups: []placement.Group{
		{ID: "own", Match: placement.Selector{ClusterIDs: []string{"us"}}, Spillover: placement.CapacityOnly},
		{ID: "fallback", Match: placement.Selector{ClusterIDs: []string{"eu"}}},
	}}
	router.Observe = func(_ context.Context, cell PlacementCell, _ PlacementRouteRequest) (PlacementCellObservation, error) {
		if cell.ID == "us-cell" {
			return PlacementCellObservation{}, errors.New("unreachable")
		}
		return observations[cell.ID], nil
	}
	router.Prepare = func(context.Context, PlacementCell, PlacementPreparationRequest) (PlacementPreparationResult, error) {
		t.Fatal("unreachable preferred capacity spilled")
		return PlacementPreparationResult{}, nil
	}
	result, err := router.Route(context.Background(), req)
	if !errors.Is(err, ErrPlacementUnavailable) || result.Decision.Complete {
		t.Fatalf("incomplete inventory accepted: %+v %v", result, err)
	}
}

func TestPlacementRouterDoesNotSubstituteARejectedDestination(t *testing.T) {
	req, router, observations := placementRouteFixture()
	extra := observations["us-cell"].Candidates[0]
	extra.NodeID = "us-second"
	extra.Location = &placement.Coordinates{Latitude: 39, Longitude: -74}
	us := observations["us-cell"]
	us.Candidates = append(us.Candidates, extra)
	observations["us-cell"] = us
	var attempts []string
	router.Prepare = func(_ context.Context, _ PlacementCell, p PlacementPreparationRequest) (PlacementPreparationResult, error) {
		attempts = append(attempts, p.Choice.NodeID)
		result := matchingPreparation(p, router.Now())
		if p.Choice.NodeID == "us-cell-node" {
			result.Outcome, result.Endpoint = PlacementNodeUnavailable, ""
		}
		return result, nil
	}
	result, err := router.Route(context.Background(), req)
	if err != nil || result.Preparation.NodeID != "us-second" || !slices.Equal(attempts, []string{"us-cell-node", "us-second"}) {
		t.Fatalf("exact ranked retry failed: %+v %v %v", result, err, attempts)
	}
}

func TestPlacementRouterRejectsMismatchedPreparation(t *testing.T) {
	for name, mutate := range map[string]func(*PlacementPreparationResult){
		"tenant":           func(p *PlacementPreparationResult) { p.TenantID = "other" },
		"object":           func(p *PlacementPreparationResult) { p.ObjectID = "other" },
		"source":           func(p *PlacementPreparationResult) { p.SourceGeneration = "source-2" },
		"cluster":          func(p *PlacementPreparationResult) { p.ClusterID = "eu" },
		"node":             func(p *PlacementPreparationResult) { p.NodeID = "another-edge" },
		"protocol":         func(p *PlacementPreparationResult) { p.Protocol = "webrtc" },
		"policy":           func(p *PlacementPreparationResult) { p.PolicyRevision++ },
		"parent":           func(p *PlacementPreparationResult) { p.ParentRevision++ },
		"attempt":          func(p *PlacementPreparationResult) { p.AttemptID = "another-attempt" },
		"expiry":           func(p *PlacementPreparationResult) { p.ExpiresAt = time.Time{} },
		"unbounded_expiry": func(p *PlacementPreparationResult) { p.ExpiresAt = p.ExpiresAt.Add(time.Hour) },
		"renewed_evidence": func(p *PlacementPreparationResult) { p.ExpiresAt = p.ExpiresAt.Add(time.Nanosecond) },
		"empty_endpoint":   func(p *PlacementPreparationResult) { p.Endpoint = "" },
	} {
		t.Run(name, func(t *testing.T) {
			req, router, _ := placementRouteFixture()
			router.Prepare = func(_ context.Context, _ PlacementCell, p PlacementPreparationRequest) (PlacementPreparationResult, error) {
				result := matchingPreparation(p, router.Now())
				mutate(&result)
				return result, nil
			}
			if _, err := router.Route(context.Background(), req); !errors.Is(err, ErrPlacementPreparation) {
				t.Fatalf("substituted preparation accepted: %v", err)
			}
		})
	}
}

// A destination whose preparation fails is not eligible for the request; the
// router places the viewer on the next best candidate. Staging: a US replica
// being down refused EU viewers for 25 s although the local edge was fine.
func TestPlacementRouterFailedPreparationMovesToNextCandidate(t *testing.T) {
	req, router, _ := placementRouteFixture()
	unreachable := errors.New("peer unreachable")
	var tried []string
	router.Prepare = func(_ context.Context, _ PlacementCell, p PlacementPreparationRequest) (PlacementPreparationResult, error) {
		tried = append(tried, p.Choice.NodeID)
		if len(tried) == 1 {
			return PlacementPreparationResult{}, unreachable
		}
		return matchingPreparation(p, router.Now()), nil
	}
	result, err := router.Route(context.Background(), req)
	if err != nil {
		t.Fatalf("route: %v (tried %v)", err, tried)
	}
	if len(tried) != 2 || tried[0] == tried[1] || result.Preparation.NodeID != tried[1] {
		t.Fatalf("tried %v, placed on %q; want the second candidate", tried, result.Preparation.NodeID)
	}
}

// When every candidate fails to prepare, the caller gets the preparation
// error, not a generic refusal.
func TestPlacementRouterReportsPreparationErrorWhenNoCandidatePrepares(t *testing.T) {
	req, router, _ := placementRouteFixture()
	unreachable := errors.New("peer unreachable")
	router.Prepare = func(context.Context, PlacementCell, PlacementPreparationRequest) (PlacementPreparationResult, error) {
		return PlacementPreparationResult{}, unreachable
	}
	if _, err := router.Route(context.Background(), req); !errors.Is(err, unreachable) {
		t.Fatalf("route error = %v, want the preparation error", err)
	}
}

func TestPlacementRouterRejectsCrossTenantAndUnownedNodeFacts(t *testing.T) {
	for _, wrongTenant := range []bool{false, true} {
		req, router, observations := placementRouteFixture()
		if wrongTenant {
			observations["us-cell"].Candidates[0].TenantID = "other"
		} else {
			observations["us-cell"].Candidates[0].ClusterID = "eu"
		}
		if _, err := router.Route(context.Background(), req); !errors.Is(err, ErrPlacementObservation) {
			t.Fatalf("unowned facts accepted: %v", err)
		}
	}
}

func TestPlacementRouterDiscoveryLeavesBudgetForHealthyDestination(t *testing.T) {
	req, router, observations := placementRouteFixture()
	router.Observe = func(ctx context.Context, cell PlacementCell, _ PlacementRouteRequest) (PlacementCellObservation, error) {
		if cell.ID == "us-cell" {
			<-ctx.Done()
			return PlacementCellObservation{}, ctx.Err()
		}
		return observations[cell.ID], nil
	}
	router.Prepare = func(ctx context.Context, _ PlacementCell, req PlacementPreparationRequest) (PlacementPreparationResult, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) < time.Second {
			t.Fatal("unreachable peer consumed the preparation budget")
		}
		return matchingPreparation(req, router.Now()), nil
	}
	result, err := router.Route(context.Background(), req)
	if err != nil || result.Preparation.ClusterID != "eu" || result.Decision.Complete {
		t.Fatalf("healthy same-priority destination lost after peer timeout: %+v %v", result, err)
	}
}

func TestPlacementRouterUsesTheFullDiscoveryBudgetForEveryCell(t *testing.T) {
	req, router, observations := placementRouteFixture()
	router.Observe = func(ctx context.Context, cell PlacementCell, _ PlacementRouteRequest) (PlacementCellObservation, error) {
		select {
		case <-time.After(1100 * time.Millisecond):
			return observations[cell.ID], nil
		case <-ctx.Done():
			return PlacementCellObservation{}, ctx.Err()
		}
	}
	result, err := router.Route(context.Background(), req)
	if err != nil || result.Preparation.ClusterID != "us" || !result.Decision.Complete {
		t.Fatalf("healthy cells were cut off before the discovery deadline: %+v %v", result, err)
	}
}

func TestPlacementRouterReobservesTransientCellFailure(t *testing.T) {
	req, router, observations := placementRouteFixture()
	calls := map[string]int{}
	var mu sync.Mutex
	router.Observe = func(_ context.Context, cell PlacementCell, _ PlacementRouteRequest) (PlacementCellObservation, error) {
		mu.Lock()
		calls[cell.ID]++
		first := calls[cell.ID] == 1
		mu.Unlock()
		if cell.ID == "eu-cell" && first {
			return PlacementCellObservation{}, errors.New("placement inventory rejected: stamp_skew")
		}
		return observations[cell.ID], nil
	}
	got, err := router.Route(context.Background(), req)
	if err != nil || got.Preparation.ClusterID == "" || calls["eu-cell"] != 2 || calls["us-cell"] != 1 {
		t.Fatalf("transient cell failure refused the route: %+v, %v, calls=%v", got, err, calls)
	}
	if !got.Decision.Complete {
		t.Fatal("recovered cell left the census incomplete")
	}
}

func TestPlacementRouterReanchorsSkewedPeerClocks(t *testing.T) {
	for _, skew := range []time.Duration{5 * time.Second, -10 * time.Second, time.Hour} {
		req, router, observations := placementRouteFixture()
		now := router.Now()
		peer := observations["us-cell"]
		peer.ObservedAt = now.Add(skew)
		peer.ExpiresAt = peer.ObservedAt.Add(20 * time.Second)
		for i := range peer.Candidates {
			peer.Candidates[i].ObservedAt = peer.ObservedAt.Add(-time.Second)
			peer.Candidates[i].ExpiresAt = peer.ExpiresAt
		}
		observations["us-cell"] = peer
		evaluation, err := router.Evaluate(context.Background(), req)
		if err != nil || !evaluation.Decision.Complete {
			t.Fatalf("peer clock skew %s refused fresh facts: %+v, %v", skew, evaluation.Decision, err)
		}
		if !evaluation.ExpiresAt.Equal(now.Add(20*time.Second)) && !evaluation.ExpiresAt.Before(now.Add(20*time.Second)) {
			t.Fatalf("peer clock skew %s extended the lifetime: %s", skew, evaluation.ExpiresAt)
		}
	}
}

func TestPlacementRouterIncompleteRefusalIsDistinguishable(t *testing.T) {
	req, router, _ := placementRouteFixture()
	router.Observe = func(context.Context, PlacementCell, PlacementRouteRequest) (PlacementCellObservation, error) {
		return PlacementCellObservation{}, errors.New("peer unavailable")
	}
	_, err := router.Route(context.Background(), req)
	if !errors.Is(err, ErrPlacementUnavailable) || !errors.Is(err, ErrPlacementObservationIncomplete) {
		t.Fatalf("incomplete census refusal not distinguishable: %v", err)
	}
}

// A destination with no current assessment is explained by what is missing: a node that has not
// reported metrics since its connection came up names that report, and a node outside the
// observation says so.
func TestUnassessedDestinationNamesTheMissingReport(t *testing.T) {
	observed := placementObservationFixture()
	observed.Snapshot.Nodes[0].MetricsObservedAt = time.Time{}
	if gap := observeOne(t, observed).EvidenceGap; gap != "metrics missing" {
		t.Fatalf("evidence gap = %q, want metrics missing", gap)
	}

	req, router, observations := placementRouteFixture()
	us := observations["us-cell"]
	us.Candidates[0].ObservedAt, us.Candidates[0].ExpiresAt, us.Candidates[0].EvidenceGap = time.Time{}, time.Time{}.Add(30*time.Second), "metrics missing"
	observations["us-cell"] = us
	evaluated, err := router.Evaluate(context.Background(), req)
	if err != nil && !errors.Is(err, ErrPlacementUnavailable) {
		t.Fatalf("evaluate: %v", err)
	}
	now := router.Now()
	if _, _, known := evaluated.AssessmentFor("us", "us-cell-node", now); known {
		t.Fatal("a node with no metrics was assessed")
	}
	if got := evaluated.UnassessedReason("us", "us-cell-node", now); got != "the node's metrics missing" {
		t.Fatalf("reason = %q", got)
	}
	if got := evaluated.UnassessedReason("us", "absent-node", now); got != "the node is not in this cell's placement observation" {
		t.Fatalf("reason for an unobserved node = %q", got)
	}
}

// A source that no longer serves the stream refuses every destination alike,
// so the router answers at once instead of trying the next candidate and
// replacing the offline refusal with that candidate's error.
func TestPlacementRouterStopsWhenTheSourceIsOffline(t *testing.T) {
	req, router, _ := placementRouteFixture()
	prepares := 0
	router.Prepare = func(context.Context, PlacementCell, PlacementPreparationRequest) (PlacementPreparationResult, error) {
		prepares++
		if prepares == 1 {
			return PlacementPreparationResult{}, ErrPlacementSourceOffline
		}
		return PlacementPreparationResult{}, errors.New("unrelated destination failure")
	}
	_, err := router.Route(context.Background(), req)
	if !errors.Is(err, ErrPlacementSourceOffline) || prepares != 1 {
		t.Fatalf("offline source: err=%v after %d preparations, want the offline refusal after one", err, prepares)
	}
}

// A pinned protocol that none of the nodes able to serve offers is refused as
// not offered. Any node that is only full, or could serve it, keeps the refusal
// retryable. Peer cells report just "unavailable", so no detail is set here.
func TestPlacementRouterNamesAProtocolNoServingNodeOffers(t *testing.T) {
	const down = placement.CapacityUnavailable
	for name, tc := range map[string]struct {
		pinned, unpinned map[string]placement.Capacity
		want             bool
	}{
		"no node offers it":        {map[string]placement.Capacity{"eu-cell": down, "us-cell": down}, nil, true},
		"one down, one without it": {map[string]placement.Capacity{"eu-cell": down, "us-cell": down}, map[string]placement.Capacity{"eu-cell": down}, true},
		"offered by a full node":   {map[string]placement.Capacity{"eu-cell": down, "us-cell": placement.CapacityExhausted}, nil, false},
		"every node is down":       {map[string]placement.Capacity{"eu-cell": down, "us-cell": down}, map[string]placement.Capacity{"eu-cell": down, "us-cell": down}, false},
	} {
		t.Run(name, func(t *testing.T) {
			req, router, observations := placementRouteFixture()
			router.Observe = func(_ context.Context, cell PlacementCell, asked PlacementRouteRequest) (PlacementCellObservation, error) {
				capacities := tc.pinned
				if asked.Protocol != req.Protocol {
					capacities = tc.unpinned
				}
				observation := observations[cell.ID]
				observation.Candidates = slices.Clone(observation.Candidates)
				if capacity, set := capacities[cell.ID]; set {
					observation.Candidates[0].Capacity = capacity
				}
				return observation, nil
			}
			_, routeErr := router.Route(t.Context(), req)
			_, evaluateErr := router.Evaluate(t.Context(), req)
			for _, err := range []error{routeErr, evaluateErr} {
				if !errors.Is(err, ErrPlacementUnavailable) || errors.Is(err, ErrPlacementProtocolNotOffered) != tc.want {
					t.Errorf("refusal %v, want not offered = %v", err, tc.want)
				}
			}
		})
	}
}
