package balancer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/placement"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
)

const (
	placementRouteTimeout       = 5 * time.Second
	placementDiscoveryTimeout   = 2 * time.Second
	placementFanout             = 4
	placementMaxCells           = 64
	placementMaxPrepareAttempts = 8
)

var (
	ErrPlacementUnavailable = errors.New("no permitted placement destination is available")
	// ErrPlacementObservationIncomplete accompanies ErrPlacementUnavailable when
	// the refusal came from cells that could not be observed, not from a complete
	// census with no permitted destination. Callers answer it as retryable.
	ErrPlacementObservationIncomplete = errors.New("placement observation is incomplete")
	ErrPlacementObservation           = errors.New("invalid placement observation")
	ErrPlacementPreparation           = errors.New("invalid placement preparation acknowledgement")
	// ErrPlacementProtocolNotOffered accompanies ErrPlacementUnavailable when the
	// nodes that can serve the viewer do not offer the requested protocol, as
	// their Mist reports it. Asking again does not change that.
	ErrPlacementProtocolNotOffered = errors.New("no serving node offers the requested protocol")
	// ErrPlacementSourceOffline is a preparation refusal because the source no
	// longer serves the stream. No other destination can be prepared from it.
	ErrPlacementSourceOffline = errors.New("placement source is not serving the stream")
)

// PlacementCell is resolved from current entitlement and topology authority.
// Multiple virtual clusters in one control cell share one discovery call.
type PlacementCell struct {
	ID         string
	ClusterIDs []string
}

type PlacementRouteRequest struct {
	TenantID               string
	ObjectID               string
	InternalName           string
	SourceGeneration       string
	Verb                   placement.Verb
	Protocol               string
	Policy                 *placement.Policy
	PolicyDigest           string
	PolicyRevision         uint64
	ParentRevision         uint64
	TenantAuthorityVersion int64
	ObjectAuthorityVersion int64
	Location               *placement.Coordinates
	ActiveIngestClusterID  string
	Cells                  []PlacementCell
	// ArrivalClusterIDs are the clusters of the cell that received the client's request; they
	// stand in for the client's location when Location is unknown.
	ArrivalClusterIDs []string
}

type PlacementCellObservation struct {
	Candidates []placement.Candidate
	Complete   bool
	ObservedAt time.Time
	ExpiresAt  time.Time
}

type PlacementPreparationRequest struct {
	Route     PlacementRouteRequest
	Choice    placement.Choice
	AttemptID string
	ExpiresAt time.Time
}

type PlacementPreparationOutcome string

const (
	PlacementAccepted          PlacementPreparationOutcome = "accepted"
	PlacementFull              PlacementPreparationOutcome = "capacity_exhausted"
	PlacementNodeUnavailable   PlacementPreparationOutcome = "node_unavailable"
	PlacementSourceUnavailable PlacementPreparationOutcome = "source_unavailable"
)

type PlacementPreparationResult struct {
	// Region is display metadata attached by the coordinator from its observed node.
	Region           string
	Outcome          PlacementPreparationOutcome
	TenantID         string
	ObjectID         string
	SourceGeneration string
	ClusterID        string
	NodeID           string
	Protocol         string
	PolicyRevision   uint64
	PolicyDigest     string
	ParentRevision   uint64
	AttemptID        string
	ExpiresAt        time.Time
	// Endpoint is owned by the selected destination: a playback URL for serve,
	// or a credential-free publishing template for ingest.
	Endpoint      string
	PublicBaseURL string
	OutputsJSON   string
	// PlaybackFormats is the destination node's typed catalog, nil when the
	// destination cell sent none.
	PlaybackFormats *commonpb.PlaybackFormatCatalog
	Ready           bool
}

type PlacementRouteResult struct {
	Decision    placement.Decision
	Preparation PlacementPreparationResult
}

// PlacementRouter shares discovery/evaluation/exact-node preparation between
// front doors. Observe is read-only; Prepare owns final admission revalidation
// and durable idempotency, including reconciliation after an ambiguous reply.
type PlacementRouter struct {
	Observe func(context.Context, PlacementCell, PlacementRouteRequest) (PlacementCellObservation, error)
	Prepare func(context.Context, PlacementCell, PlacementPreparationRequest) (PlacementPreparationResult, error)
	Now     func() time.Time
	// Seed supplies each evaluation's tie-break seed, spreading concurrent requests over
	// near-equal nodes. Nil evaluates deterministically.
	Seed func() uint64
	// Logger receives per-cell observation failures and refused evaluations;
	// a refusal is otherwise a bare "no permitted destination" to the caller.
	Logger logging.Logger
}

// placementRefusal distinguishes an incomplete census from a complete one that
// found no permitted destination; both remain ErrPlacementUnavailable.
func (router PlacementRouter) placementRefusal(ctx context.Context, req PlacementRouteRequest, decision placement.Decision, candidates []placement.Candidate) error {
	if decision.Reason == placement.ObservationIncomplete {
		return fmt.Errorf("%w: %w", ErrPlacementUnavailable, ErrPlacementObservationIncomplete)
	}
	if router.protocolNotOffered(ctx, req, candidates) {
		return fmt.Errorf("%w: %w", ErrPlacementUnavailable, ErrPlacementProtocolNotOffered)
	}
	return ErrPlacementUnavailable
}

// protocolNotOffered reports whether a pinned playback protocol is what refused
// a viewer: the same census without the pin has nodes that can serve, and every
// one of them is unavailable for the pinned protocol. Peer cells report only
// that a node is unavailable, not why, so the two censuses are compared.
func (router PlacementRouter) protocolNotOffered(ctx context.Context, req PlacementRouteRequest, pinned []placement.Candidate) bool {
	if req.Verb != placement.Serve || req.Protocol == mist.AutoPlaybackProtocol || len(pinned) == 0 {
		return false
	}
	unavailable := make(map[string]bool, len(pinned))
	for _, candidate := range pinned {
		if candidate.Capacity != placement.CapacityUnavailable {
			return false
		}
		unavailable[placementDestinationKey(candidate.ClusterID, candidate.NodeID)] = true
	}
	req.Protocol = mist.AutoPlaybackProtocol
	census, err := router.observePlacement(ctx, req)
	if err != nil {
		return false
	}
	serving := false
	for _, candidate := range census.candidates {
		if candidate.Capacity == placement.CapacityUnavailable {
			continue
		}
		if !unavailable[placementDestinationKey(candidate.ClusterID, candidate.NodeID)] {
			return false
		}
		serving = true
	}
	return serving
}

// placementCachedObservationAge is how old an observation may legitimately be
// when it is answered from a shared observation cache; older or future-dated
// facts can only come from a peer whose clock disagrees with this one.
const placementCachedObservationAge = 2 * time.Second

// observeCell observes one cell and maps a peer-clock observation onto this
// router's clock.
func (router PlacementRouter) observeCell(ctx context.Context, cell PlacementCell, req PlacementRouteRequest) (PlacementCellObservation, error) {
	started := router.now()
	observation, err := router.Observe(ctx, cell, req)
	if err != nil {
		return observation, err
	}
	return reanchorPlacementObservation(observation, started, router.now()), nil
}

// reanchorPlacementObservation corrects cross-host clock skew. A peer stamps its
// observation with its own clock; when that stamp lies after this call finished
// or well before it started, every timestamp in the observation is shifted by the
// same offset so the observation begins inside the call window. Lifetimes the
// peer granted are preserved and never extended past the freshness bound, and an
// observation whose stamp is plausible is returned unchanged.
func reanchorPlacementObservation(observation PlacementCellObservation, started, finished time.Time) PlacementCellObservation {
	if observation.ObservedAt.IsZero() {
		return observation
	}
	var anchor time.Time
	switch {
	case observation.ObservedAt.After(finished):
		anchor = finished
	case observation.ObservedAt.Before(started.Add(-placementCachedObservationAge)):
		anchor = started
	default:
		return observation
	}
	offset := anchor.Sub(observation.ObservedAt)
	shift := func(t time.Time) time.Time {
		if t.IsZero() {
			return t
		}
		return t.Add(offset)
	}
	observation.ObservedAt = anchor
	observation.ExpiresAt = shift(observation.ExpiresAt)
	if limit := anchor.Add(placementObservationLifetime); observation.ExpiresAt.After(limit) {
		observation.ExpiresAt = limit
	}
	candidates := make([]placement.Candidate, len(observation.Candidates))
	copy(candidates, observation.Candidates)
	for index := range candidates {
		candidate := &candidates[index]
		candidate.ObservedAt = shift(candidate.ObservedAt)
		candidate.ExpiresAt = shift(candidate.ExpiresAt)
		candidate.ChargingUntil = shift(candidate.ChargingUntil)
		if candidate.ExpiresAt.After(observation.ExpiresAt) {
			candidate.ExpiresAt = observation.ExpiresAt
		}
	}
	observation.Candidates = candidates
	return observation
}

// placementReobserveMinBudget is the least discovery budget worth spending on a
// second observation of a cell whose first answer was unusable.
const placementReobserveMinBudget = 500 * time.Millisecond

// reobserveUnusableCells asks each cell that errored or answered with stale
// facts once more, so a transient failure or an observation that aged in flight
// is refreshed inside the request instead of refusing the viewer.
func (router PlacementRouter) reobserveUnusableCells(ctx context.Context, req PlacementRouteRequest, observations []PlacementCellObservation, errs []error) {
	var retry []int
	for index := range req.Cells {
		if errs[index] != nil || !observations[index].Fresh(router.now()) {
			retry = append(retry, index)
		}
	}
	if len(retry) == 0 || ctx.Err() != nil {
		return
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < placementReobserveMinBudget {
		return
	}
	var group sync.WaitGroup
	for _, index := range retry {
		group.Go(func() {
			observation, err := router.observeCell(ctx, req.Cells[index], req)
			if err == nil && observation.Fresh(router.now()) {
				if router.Logger != nil {
					router.Logger.WithFields(logging.Fields{"cell_id": req.Cells[index].ID, "tenant_id": req.TenantID, "internal_name": req.InternalName, "verb": req.Verb, "first_error": errorText(errs[index])}).
						Info("Placement observation recovered on re-observation")
				}
				observations[index], errs[index] = observation, nil
				return
			}
			if err != nil {
				errs[index] = err
				return
			}
			observations[index] = observation
		})
	}
	group.Wait()
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (router PlacementRouter) logObservationFailures(req PlacementRouteRequest, errs []error, observations []PlacementCellObservation) {
	if router.Logger == nil {
		return
	}
	now := router.now()
	for index, err := range errs {
		fields := logging.Fields{"cell_id": req.Cells[index].ID, "tenant_id": req.TenantID, "internal_name": req.InternalName, "verb": req.Verb}
		switch {
		case err != nil:
			router.Logger.WithError(err).WithFields(fields).Warn("Placement observation failed for cell after re-observation")
		case !observations[index].Fresh(now):
			observation := observations[index]
			fields["now"] = now.Format(time.RFC3339Nano)
			fields["observed_at"] = observation.ObservedAt.Format(time.RFC3339Nano)
			fields["expires_at"] = observation.ExpiresAt.Format(time.RFC3339Nano)
			fields["remaining_ms"] = observation.ExpiresAt.Sub(now).Milliseconds()
			router.Logger.WithFields(fields).Warn("Placement observation for cell is not fresh after re-observation")
		}
	}
}

func (router PlacementRouter) logPreparationFailure(req PlacementRouteRequest, choice placement.Choice, err error) {
	if router.Logger == nil {
		return
	}
	router.Logger.WithError(err).WithFields(logging.Fields{
		"tenant_id": req.TenantID, "internal_name": req.InternalName, "verb": req.Verb,
		"cluster_id": choice.ClusterID, "node_id": choice.NodeID,
	}).Warn("Placement preparation failed; trying the next candidate")
}

func (router PlacementRouter) logRefusal(req PlacementRouteRequest, decision placement.Decision, candidates []placement.Candidate, now time.Time) {
	if router.Logger == nil {
		return
	}
	evidence := make(map[string]placement.Candidate, len(candidates))
	for _, candidate := range candidates {
		evidence[placementDestinationKey(candidate.ClusterID, candidate.NodeID)] = candidate
	}
	assessments := make([]string, 0, min(len(decision.Assessments), 20))
	for _, assessment := range decision.Assessments {
		if len(assessments) == cap(assessments) {
			break
		}
		line := assessment.ClusterID + "/" + assessment.NodeID + ":" + assessment.GroupID + ":" + string(assessment.Reason)
		if candidate, ok := evidence[placementDestinationKey(assessment.ClusterID, assessment.NodeID)]; ok {
			// Freshness inputs explain stale_telemetry and unknown_capacity without a debugger.
			line += fmt.Sprintf(" observed=%s expires=%s capacity=%s presence=%s", candidate.ObservedAt.Format(time.RFC3339Nano), candidate.ExpiresAt.Format(time.RFC3339Nano), candidate.Capacity, candidate.Presence)
			if candidate.CapacityDetail != "" {
				line += " detail=" + candidate.CapacityDetail
			}
			if candidate.EvidenceGap != "" {
				line += " evidence=" + candidate.EvidenceGap
			}
		}
		assessments = append(assessments, line)
	}
	router.Logger.WithFields(logging.Fields{
		"tenant_id": req.TenantID, "internal_name": req.InternalName, "verb": req.Verb, "reason": decision.Reason, "now": now.Format(time.RFC3339Nano),
		"complete": decision.Complete, "cells": len(req.Cells), "assessed": len(decision.Assessments), "assessments": assessments,
	}).Warn("Placement evaluation found no permitted destination")
}

type placementCensus struct {
	request      PlacementRouteRequest
	observations []PlacementCellObservation
	errors       []error
	candidates   []placement.Candidate
	destinations map[string]PlacementCell
	complete     bool
}

// PlacementEvaluation is a read-only policy decision. Its expiry bounds all
// returned choices and the cross-cell evidence supporting pool transitions.
// It is not a capacity reservation or a first-media attestation.
type PlacementEvaluation struct {
	Decision          placement.Decision
	ExpiresAt         time.Time
	candidateExpiries map[[2]string]time.Time
	// observed holds every observed candidate, including those of an evaluation
	// that failed, so a missing assessment can be explained.
	observed map[[2]string]placement.Candidate
}

// UnassessedReason says why AssessmentFor has no current assessment of a
// destination: the node was not observed, one of its own reports is missing or
// stale, or its evidence ran out.
func (evaluation PlacementEvaluation) UnassessedReason(clusterID, nodeID string, now time.Time) string {
	candidate, listed := evaluation.observed[[2]string{clusterID, nodeID}]
	switch {
	case !listed:
		return "the node is not in this cell's placement observation"
	case candidate.EvidenceGap != "":
		return "the node's " + candidate.EvidenceGap
	case !now.Before(candidate.ExpiresAt):
		return "the node's evidence expired at " + candidate.ExpiresAt.Format(time.RFC3339Nano)
	default:
		return "the placement decision has no assessment of the node"
	}
}

// UnavailableDetail names the observed condition that made a destination
// unable to take the request, or "" when none was observed.
func (evaluation PlacementEvaluation) UnavailableDetail(clusterID, nodeID string) string {
	candidate, listed := evaluation.observed[[2]string{clusterID, nodeID}]
	if !listed || candidate.Capacity != placement.CapacityUnavailable {
		return ""
	}
	return candidate.CapacityDetail
}

// AssessmentFor returns only an exact candidate with still-current observation
// evidence. An omitted node or expired row cannot certify a preparation refusal.
func (evaluation PlacementEvaluation) AssessmentFor(clusterID, nodeID string, now time.Time) (placement.Assessment, time.Time, bool) {
	expiry, known := evaluation.candidateExpiries[[2]string{clusterID, nodeID}]
	if !known || !now.Before(expiry) {
		return placement.Assessment{}, time.Time{}, false
	}
	for _, assessment := range evaluation.Decision.Assessments {
		if assessment.ClusterID == clusterID && assessment.NodeID == nodeID {
			return assessment, expiry, true
		}
	}
	return placement.Assessment{}, time.Time{}, false
}

func (router PlacementRouter) Evaluate(ctx context.Context, req PlacementRouteRequest) (PlacementEvaluation, error) {
	census, err := router.observePlacement(ctx, req)
	if err != nil {
		return PlacementEvaluation{}, err
	}
	decision, expiresAt, err := census.evaluate(router.now(), census.candidates, router.seed())
	result := PlacementEvaluation{Decision: decision, ExpiresAt: expiresAt}
	result.observed = make(map[[2]string]placement.Candidate, len(census.candidates))
	for _, candidate := range census.candidates {
		result.observed[[2]string{candidate.ClusterID, candidate.NodeID}] = candidate
	}
	if err != nil {
		return result, err
	}
	result.candidateExpiries = make(map[[2]string]time.Time, len(census.candidates))
	for _, candidate := range census.candidates {
		result.candidateExpiries[[2]string{candidate.ClusterID, candidate.NodeID}] = candidate.ExpiresAt
	}
	if contextErr := ctx.Err(); contextErr != nil {
		return PlacementEvaluation{}, contextErr
	}
	if len(decision.Choices) == 0 {
		router.logRefusal(req, decision, census.candidates, router.now())
		return result, router.placementRefusal(ctx, req, decision, census.candidates)
	}
	choices := make(map[string]bool, len(decision.Choices))
	for _, choice := range decision.Choices {
		choices[placementDestinationKey(choice.ClusterID, choice.NodeID)] = true
	}
	for _, candidate := range census.candidates {
		if choices[placementDestinationKey(candidate.ClusterID, candidate.NodeID)] && candidate.ExpiresAt.Before(result.ExpiresAt) {
			result.ExpiresAt = candidate.ExpiresAt
		}
	}
	if contextErr := ctx.Err(); contextErr != nil {
		return PlacementEvaluation{}, contextErr
	}
	if !router.now().Before(result.ExpiresAt) {
		return PlacementEvaluation{}, ErrPlacementObservation
	}
	return result, nil
}

func (router PlacementRouter) now() time.Time {
	if router.Now != nil {
		return router.Now()
	}
	return time.Now()
}

func (router PlacementRouter) observePlacement(ctx context.Context, req PlacementRouteRequest) (*placementCensus, error) {
	if err := validatePlacementRoute(req); err != nil {
		return nil, err
	}
	if router.Observe == nil {
		return nil, ErrPlacementUnavailable
	}
	digest, digestErr := placement.Digest(req.Policy)
	if digestErr != nil {
		return nil, digestErr
	}
	if req.PolicyDigest != "" && req.PolicyDigest != digest {
		return nil, ErrPlacementObservation
	}
	req.PolicyDigest = digest
	observations := make([]PlacementCellObservation, len(req.Cells))
	errs := make([]error, len(req.Cells))
	discoveryCtx, discoveryCancel := context.WithTimeout(ctx, placementDiscoveryTimeout)
	defer discoveryCancel()
	var group sync.WaitGroup
	work := make(chan int)
	for range min(placementFanout, len(req.Cells)) {
		group.Go(func() {
			for index := range work {
				if discoveryCtx.Err() != nil {
					errs[index] = discoveryCtx.Err()
				} else {
					observations[index], errs[index] = router.observeCell(discoveryCtx, req.Cells[index], req)
				}
			}
		})
	}
enqueue:
	for index := range req.Cells {
		select {
		case work <- index:
		case <-discoveryCtx.Done():
			break enqueue
		}
	}
	close(work)
	group.Wait()
	router.reobserveUnusableCells(discoveryCtx, req, observations, errs)
	discoveryCancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	router.logObservationFailures(req, errs, observations)

	candidates := make([]placement.Candidate, 0)
	destinations := make(map[string]PlacementCell)
	complete := true
	for index, observation := range observations {
		if errs[index] != nil || !observation.Fresh(router.now()) {
			complete = false
			continue
		}
		complete = complete && observation.Complete
		cell := req.Cells[index]
		for _, candidate := range observation.Candidates {
			if observation.ExpiresAt.Before(candidate.ExpiresAt) {
				candidate.ExpiresAt = observation.ExpiresAt
			}
			if candidate.TenantID != req.TenantID || candidate.NodeID == "" || !slices.Contains(cell.ClusterIDs, candidate.ClusterID) {
				return nil, ErrPlacementObservation
			}
			key := placementDestinationKey(candidate.ClusterID, candidate.NodeID)
			if _, exists := destinations[key]; exists {
				return nil, ErrPlacementObservation
			}
			destinations[key] = cell
			candidates = append(candidates, candidate)
			if len(candidates) > 4096 {
				return nil, ErrPlacementObservation
			}
		}
	}

	return &placementCensus{request: req, observations: observations, errors: errs, candidates: candidates, destinations: destinations, complete: complete}, nil
}

func (router PlacementRouter) seed() uint64 {
	if router.Seed == nil {
		return 0
	}
	return router.Seed()
}

func (census *placementCensus) evaluate(now time.Time, candidates []placement.Candidate, seed uint64) (placement.Decision, time.Time, error) {
	evaluationComplete := census.complete
	var decisionUntil time.Time
	for index, observation := range census.observations {
		if census.errors[index] != nil || !observation.Fresh(now) {
			evaluationComplete = false
			continue
		}
		if decisionUntil.IsZero() || observation.ExpiresAt.Before(decisionUntil) {
			decisionUntil = observation.ExpiresAt
		}
	}
	req := census.request
	decision, err := placement.Evaluate(placement.Request{
		TenantID: req.TenantID, Verb: req.Verb, Policy: req.Policy, Now: now, Location: req.Location,
		Candidates: candidates, Complete: evaluationComplete, ActiveIngestClusterID: req.ActiveIngestClusterID,
		ArrivalClusterIDs: req.ArrivalClusterIDs, TieBreakSeed: seed,
	})
	return decision, decisionUntil, err
}

func (router PlacementRouter) Route(ctx context.Context, req PlacementRouteRequest) (PlacementRouteResult, error) {
	if router.Prepare == nil {
		return PlacementRouteResult{}, ErrPlacementUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, placementRouteTimeout)
	defer cancel()
	census, observationErr := router.observePlacement(ctx, req)
	if observationErr != nil {
		return PlacementRouteResult{}, observationErr
	}
	req = census.request
	candidates, destinations := census.candidates, census.destinations
	now := router.now
	var result PlacementRouteResult
	var lastPrepareErr error
	for range placementMaxPrepareAttempts {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		evaluatedAt := now()
		decision, decisionUntil, err := census.evaluate(evaluatedAt, candidates, router.seed())
		result.Decision = decision
		if err != nil {
			return result, err
		}
		if len(decision.Choices) == 0 {
			router.logRefusal(req, decision, candidates, evaluatedAt)
			if lastPrepareErr != nil {
				return result, lastPrepareErr
			}
			return result, router.placementRefusal(ctx, req, decision, candidates)
		}
		choice := decision.Choices[0]
		for _, candidate := range candidates {
			if candidate.ClusterID == choice.ClusterID && candidate.NodeID == choice.NodeID && candidate.ExpiresAt.Before(decisionUntil) {
				decisionUntil = candidate.ExpiresAt
			}
		}
		cell := destinations[placementDestinationKey(choice.ClusterID, choice.NodeID)]
		issuedAt := now().Truncate(time.Millisecond)
		if bounded := issuedAt.Add(placement.PreparationLifetime); bounded.Before(decisionUntil) {
			decisionUntil = bounded
		}
		remaining := decisionUntil.Sub(now())
		if remaining <= 0 {
			return result, ErrPlacementObservation
		}
		attemptID, idErr := placement.NewPreparationAttemptID(issuedAt)
		if idErr != nil {
			return result, idErr
		}
		attempt := PlacementPreparationRequest{Route: req, Choice: choice, AttemptID: attemptID, ExpiresAt: decisionUntil}
		prepareCtx, prepareCancel := context.WithTimeout(ctx, remaining)
		prepared, prepareErr := router.Prepare(prepareCtx, cell, attempt)
		if prepareErr == nil {
			// An answer after the attempt's deadline is not a preparation.
			prepareErr = prepareCtx.Err()
		}
		prepareCancel()
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if errors.Is(prepareErr, ErrPlacementSourceOffline) {
			return result, prepareErr
		}
		if prepareErr != nil {
			// A destination that cannot be prepared is not eligible for this
			// request; the next best candidate is. The failed attempt is never
			// reported as success: whatever the destination reserved for it
			// expires with the attempt.
			router.logPreparationFailure(req, choice, prepareErr)
			lastPrepareErr = prepareErr
			for index := range candidates {
				if candidates[index].ClusterID == choice.ClusterID && candidates[index].NodeID == choice.NodeID {
					candidates[index].Capacity = placement.CapacityUnavailable
					candidates[index].CapacityDetail = "preparation_failed"
				}
			}
			continue
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if !preparationMatches(attempt, prepared, now()) {
			return result, ErrPlacementPreparation
		}
		if prepared.Outcome == PlacementAccepted {
			if prepared.Endpoint == "" || !now().Before(decisionUntil) {
				return result, ErrPlacementPreparation
			}
			// Display metadata comes from the exact observed destination, never an
			// unverified field in a remote preparation acknowledgement.
			prepared.Region = ""
			for _, candidate := range candidates {
				if candidate.ClusterID == choice.ClusterID && candidate.NodeID == choice.NodeID {
					prepared.Region = candidate.Region
					break
				}
			}
			result.Preparation = prepared
			return result, nil
		}
		for index := range candidates {
			candidate := &candidates[index]
			if candidate.ClusterID != choice.ClusterID || candidate.NodeID != choice.NodeID {
				continue
			}
			switch prepared.Outcome {
			case PlacementFull:
				candidate.Capacity = placement.CapacityExhausted
			case PlacementNodeUnavailable:
				candidate.Capacity = placement.CapacityUnavailable
				candidate.CapacityDetail = "preparation_node_unavailable"
			case PlacementSourceUnavailable:
				candidate.Presence, candidate.SourceFeasible = placement.Absent, false
				if req.Verb == placement.Ingest {
					candidate.Capacity = placement.CapacityUnavailable
					candidate.CapacityDetail = "preparation_source_unavailable"
				}
			default:
				return result, ErrPlacementPreparation
			}
		}
	}
	if lastPrepareErr != nil {
		return result, lastPrepareErr
	}
	return result, ErrPlacementUnavailable
}

func (observation PlacementCellObservation) Fresh(now time.Time) bool {
	return !observation.ObservedAt.IsZero() && !observation.ObservedAt.After(now) && now.Before(observation.ExpiresAt) &&
		!observation.ExpiresAt.After(observation.ObservedAt.Add(placementObservationLifetime))
}

func validatePlacementRoute(req PlacementRouteRequest) error {
	if req.TenantID == "" || req.ObjectID == "" || req.InternalName == "" || req.Protocol == "" || len(req.Cells) > placementMaxCells || (req.Verb != placement.Ingest && req.Verb != placement.Serve) {
		return fmt.Errorf("placement route requires bounded tenant, object, verb, protocol and cells")
	}
	if err := placement.Validate(req.Policy); err != nil {
		return err
	}
	cells, clusters := map[string]bool{}, map[string]bool{}
	for _, cell := range req.Cells {
		if cell.ID == "" || cells[cell.ID] || len(cell.ClusterIDs) == 0 || len(cell.ClusterIDs) > 4096 {
			return ErrPlacementObservation
		}
		cells[cell.ID] = true
		for _, cluster := range cell.ClusterIDs {
			if cluster == "" || clusters[cluster] {
				return ErrPlacementObservation
			}
			clusters[cluster] = true
		}
	}
	return nil
}

func placementDestinationKey(cluster, node string) string {
	return fmt.Sprintf("%d:%s%s", len(cluster), cluster, node)
}

// PrepareExact prepares a destination already admitted by policy. It cannot
// choose a different node; a refusal or mismatched acknowledgement fails closed.
func (router PlacementRouter) PrepareExact(ctx context.Context, cell PlacementCell, req PlacementPreparationRequest) (PlacementPreparationResult, error) {
	if router.Prepare == nil {
		return PlacementPreparationResult{}, ErrPlacementUnavailable
	}
	ctx, cancel := context.WithDeadline(ctx, req.ExpiresAt)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return PlacementPreparationResult{}, err
	}
	result, err := router.Prepare(ctx, cell, req)
	if err != nil {
		return PlacementPreparationResult{}, err
	}
	if err = ctx.Err(); err != nil {
		return PlacementPreparationResult{}, err
	}
	if !preparationMatches(req, result, router.now()) || result.Outcome != PlacementAccepted || result.Endpoint == "" {
		return PlacementPreparationResult{}, ErrPlacementPreparation
	}
	return result, nil
}

func preparationMatches(req PlacementPreparationRequest, result PlacementPreparationResult, now time.Time) bool {
	return result.TenantID == req.Route.TenantID && result.ObjectID == req.Route.ObjectID && result.SourceGeneration == req.Route.SourceGeneration &&
		result.ClusterID == req.Choice.ClusterID && result.NodeID == req.Choice.NodeID && result.Protocol == req.Route.Protocol &&
		result.PolicyRevision == req.Route.PolicyRevision && result.ParentRevision == req.Route.ParentRevision && result.AttemptID == req.AttemptID &&
		result.PolicyDigest == req.Route.PolicyDigest &&
		result.ExpiresAt.After(now) && !result.ExpiresAt.After(req.ExpiresAt) && !result.ExpiresAt.After(now.Add(time.Minute))
}
