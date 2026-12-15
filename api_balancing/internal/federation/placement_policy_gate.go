package federation

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"frameworks/api_balancing/internal/balancer"
	localauthority "frameworks/api_balancing/internal/mediaauthority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/placement"
	placementpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_placement"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// PlacementIngestFenceReader returns the current ownership constraint, including
// a verified empty result when no publisher holds a cluster, or the signed
// outage owner while that cannot be read. Unknown must error. Final publisher
// admission still requires its atomic ownership claim or verified outage owner.
type PlacementIngestFenceReader interface {
	IngestOwnership(context.Context, PlacementIngestIdentity) (PlacementIngestOwnership, error)
}

// PlacementIngestIdentity binds the connected ownership read to the exact
// signed object, not just a reusable internal stream name, and carries that
// object's signed outage owner from the same authority snapshot.
type PlacementIngestIdentity struct {
	TenantID              string
	ObjectID              string
	InternalName          string
	OutageIngestClusterID string
}

// ErrProtocolNotOffered reports that the destination node does not advertise
// a listener for the requested protocol. It is a property of the node, so the
// same connection retried on that node is refused again.
var ErrProtocolNotOffered = errors.New("protocol not offered by this node")

// NoSourcePathError reports a destination without a current path to the
// source. Only an authoritative refusal can make that condition terminal.
type NoSourcePathError struct {
	ClusterID, NodeID string
}

func (e *NoSourcePathError) Error() string {
	return fmt.Sprintf("selected destination %s/%s cannot be assessed (%s)", e.ClusterID, e.NodeID, placement.NoSourcePath)
}

func (e *NoSourcePathError) GRPCStatus() *status.Status {
	return status.New(codes.Unavailable, e.Error())
}

// ErrPlacementAuthorityChanged reports that signed authority changed on every
// decision round. Each round re-decides on the newer snapshot, so this is not a
// refusal by policy; the caller retries.
var ErrPlacementAuthorityChanged = errors.New("placement authority kept changing while the decision was made")

// placementAuthorityRounds bounds how often one decision is re-made on a newer
// authority snapshot inside the caller's budget.
const placementAuthorityRounds = 3

type placementAuthorityChangedError struct{ rounds int }

func (err *placementAuthorityChangedError) Error() string {
	return fmt.Sprintf("%s (%d rounds)", ErrPlacementAuthorityChanged.Error(), err.rounds)
}

func (err *placementAuthorityChangedError) Is(target error) bool {
	return target == ErrPlacementAuthorityChanged
}

// GRPCStatus reports the conflict as Aborted: retrying the whole operation
// resolves it, and it is neither a policy refusal nor a missing dependency.
func (err *placementAuthorityChangedError) GRPCStatus() *status.Status {
	return status.New(codes.Aborted, err.Error())
}

// placementDecisionFactsEqual reports whether two snapshots decide placement
// identically. Version counters and the authority lifetime advance with every
// compilation, including the one a publisher's own ownership claim triggers,
// without changing any fact a decision reads. Each cluster's AuthorityUntil is
// that same lifetime copied per cluster, so a renewal that re-signs unchanged
// facts compares equal.
func placementDecisionFactsEqual(a, b balancer.PlacementAuthority) bool {
	return reflect.DeepEqual(placementDecisionFacts(a), placementDecisionFacts(b))
}

func placementDecisionFacts(authority balancer.PlacementAuthority) balancer.PlacementAuthority {
	authority.TenantAuthorityVersion, authority.ObjectAuthorityVersion, authority.ExpiresAt = 0, 0, time.Time{}
	if authority.Clusters != nil {
		clusters := make(map[string]balancer.PlacementClusterFacts, len(authority.Clusters))
		for id, facts := range authority.Clusters {
			facts.AuthorityUntil = time.Time{}
			clusters[id] = facts
		}
		authority.Clusters = clusters
	}
	return authority
}

// PlacementPolicyGate reuses global observation and policy evaluation without
// invoking preparation. Routing preferences cannot be revalidated from only the
// selected destination's inventory: omitted preferred cells are not empty cells.
type PlacementPolicyGate struct {
	CellID      string
	Authority   PlacementAuthorityReader
	IngestFence PlacementIngestFenceReader
	Router      balancer.PlacementRouter
	Now         func() time.Time
}

type PlacementPolicyValidation struct {
	TenantAuthorityVersion int64
	ObjectAuthorityVersion int64
	Choice                 placement.Choice
	ExpiresAt              time.Time
	Outcome                placementpb.PreparationOutcome
	// UnavailableDetail names the observed condition behind a
	// NODE_UNAVAILABLE outcome.
	UnavailableDetail string
	// Request is the preparation restated under the authority that decided
	// it. It differs from the caller's request only when the destination
	// holds newer policy than the coordinator.
	Request *placementpb.PreparePlacementRequest
}

func (gate *PlacementPolicyGate) Validate(ctx context.Context, req *placementpb.PreparePlacementRequest) (PlacementPolicyValidation, error) {
	return gate.validate(ctx, req, PlacementIngestOwnership{})
}

func (gate *PlacementPolicyGate) validate(ctx context.Context, req *placementpb.PreparePlacementRequest, held PlacementIngestOwnership) (PlacementPolicyValidation, error) {
	result, err := gate.assess(ctx, req, held)
	if err != nil {
		return PlacementPolicyValidation{}, err
	}
	if result.Outcome == placementpb.PreparationOutcome_PREPARATION_OUTCOME_NODE_UNAVAILABLE &&
		result.UnavailableDetail == balancer.PlacementDetailProtocolUnavailable {
		return PlacementPolicyValidation{}, fmt.Errorf("%w: %s on %s/%s", ErrProtocolNotOffered, req.GetQuery().GetProtocol(), req.GetClusterId(), req.GetNodeId())
	}
	if result.Outcome != placementpb.PreparationOutcome_PREPARATION_OUTCOME_ACCEPTED {
		return PlacementPolicyValidation{}, status.Errorf(codes.FailedPrecondition, "selected destination no longer satisfies placement policy (%s)", result.Outcome)
	}
	return result, nil
}

// Assess separates a fresh exact-node refusal from missing authority, unknown
// capacity, stale telemetry or an unreachable peer. Only explicit observations
// may become refusal acknowledgements that let a coordinator evaluate fallback.
// It evaluates the complete multi-cell census, because it serves final
// admission of connections that did not come through a coordinator.
func (gate *PlacementPolicyGate) Assess(ctx context.Context, req *placementpb.PreparePlacementRequest) (PlacementPolicyValidation, error) {
	return gate.assess(ctx, req, PlacementIngestOwnership{})
}

// assess decides on ingest ownership read once for the request: held, when
// the caller already holds it, else one fence read. Rounds re-read only the
// local authority pair.
func (gate *PlacementPolicyGate) assess(ctx context.Context, req *placementpb.PreparePlacementRequest, held PlacementIngestOwnership) (PlacementPolicyValidation, error) {
	if gate == nil || gate.CellID == "" || gate.Authority == nil || gate.Router.Observe == nil {
		return PlacementPolicyValidation{}, status.Error(codes.Unavailable, "placement policy revalidation is unavailable")
	}
	if err := placement.ValidatePreparationDeadline(req, gate.now()); err != nil {
		return PlacementPolicyValidation{}, status.Error(codes.InvalidArgument, "invalid placement revalidation request")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	authority, err := gate.readAuthority(ctx, req)
	if err != nil {
		return PlacementPolicyValidation{}, err
	}
	ownership, err := gate.ingestOwnership(ctx, authority, held)
	if err != nil {
		return PlacementPolicyValidation{}, err
	}
	for round := 1; ; round++ {
		route := gate.route(req, authority, ownership.Cluster, authority.Cells)
		result, observationExpiry, err := gate.decide(ctx, req, route, false)
		if err != nil {
			return PlacementPolicyValidation{}, err
		}
		// Authority may change while other cells are being observed. A
		// decision stands only on the snapshot it was made on; a changed
		// snapshot is decided again, so only a policy that now forbids the
		// destination refuses it.
		current, err := gate.readAuthority(ctx, req)
		if err != nil {
			return PlacementPolicyValidation{}, err
		}
		if !placementDecisionFactsEqual(authority, current) {
			if round == placementAuthorityRounds {
				return PlacementPolicyValidation{}, &placementAuthorityChangedError{rounds: round}
			}
			if ownership, err = ownership.under(current); err != nil {
				return PlacementPolicyValidation{}, err
			}
			authority = current
			continue
		}
		result.Request = req
		result.ExpiresAt = req.ExpiresAt.AsTime()
		result.TenantAuthorityVersion = current.TenantAuthorityVersion
		result.ObjectAuthorityVersion = current.ObjectAuthorityVersion
		for _, expiry := range []time.Time{authority.ExpiresAt, current.ExpiresAt, observationExpiry} {
			if expiry.Before(result.ExpiresAt) {
				result.ExpiresAt = expiry
			}
		}
		return gate.finish(ctx, result)
	}
}

// CheckDestination is the destination side of a preparation. It validates
// only what this cell is authoritative for: its authority is not older than
// the coordinator's, the selected node is live with capacity, and that node's
// own verdict under the signed policy admits it. Preference between cells and
// spillover were decided by the coordinator from its complete census; the
// destination does not repeat that census, so a node the coordinator chose
// from a spillover group is accepted when the node itself is eligible.
func (gate *PlacementPolicyGate) CheckDestination(ctx context.Context, req *placementpb.PreparePlacementRequest) (PlacementPolicyValidation, error) {
	if gate == nil || gate.CellID == "" || gate.Authority == nil || gate.Router.Observe == nil {
		return PlacementPolicyValidation{}, status.Error(codes.Unavailable, "placement destination check is unavailable")
	}
	if err := placement.ValidatePreparationDeadline(req, gate.now()); err != nil {
		return PlacementPolicyValidation{}, status.Error(codes.InvalidArgument, "invalid placement preparation request")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	pair, err := gate.readPair(ctx, req)
	if err != nil {
		return PlacementPolicyValidation{}, err
	}
	authority, err := balancer.CompilePlacementAuthority(pair, placementVerb(req.GetQuery()), gate.now())
	if err != nil {
		return PlacementPolicyValidation{}, err
	}
	localQuery, err := authority.PreparationQuery(req.GetQuery(), req.GetClusterId(), gate.CellID)
	if err != nil {
		return PlacementPolicyValidation{}, status.Error(codes.FailedPrecondition, "destination cannot prepare under its authority: "+err.Error())
	}
	local := proto.CloneOf(req)
	local.Query = localQuery
	ownership, err := gate.ingestOwnership(ctx, authority, PlacementIngestOwnership{})
	if err != nil {
		return PlacementPolicyValidation{}, err
	}
	cell := balancer.PlacementCell{ID: gate.CellID, ClusterIDs: localQuery.GetClusterIds()}
	route := gate.route(local, authority, ownership.Cluster, []balancer.PlacementCell{cell})
	result, observationExpiry, err := gate.decide(ctx, req, route, true)
	if err != nil {
		return PlacementPolicyValidation{}, err
	}
	result.Request = local
	result.ExpiresAt = req.ExpiresAt.AsTime()
	result.TenantAuthorityVersion = authority.TenantAuthorityVersion
	result.ObjectAuthorityVersion = authority.ObjectAuthorityVersion
	for _, expiry := range []time.Time{authority.ExpiresAt, observationExpiry} {
		if expiry.Before(result.ExpiresAt) {
			result.ExpiresAt = expiry
		}
	}
	return gate.finish(ctx, result)
}

func (gate *PlacementPolicyGate) route(req *placementpb.PreparePlacementRequest, authority balancer.PlacementAuthority, activeCluster string, cells []balancer.PlacementCell) balancer.PlacementRouteRequest {
	route := balancer.PlacementRouteRequest{
		TenantID: authority.TenantID, ObjectID: authority.ObjectID, InternalName: authority.InternalName,
		SourceGeneration: req.Query.SourceGeneration, Verb: authority.Verb, Protocol: req.Query.Protocol,
		Policy: authority.Policy, PolicyDigest: authority.PolicyDigest, PolicyRevision: authority.PolicyRevision,
		ParentRevision: authority.ParentRevision, Cells: cells, ActiveIngestClusterID: activeCluster,
		TenantAuthorityVersion: authority.TenantAuthorityVersion, ObjectAuthorityVersion: authority.ObjectAuthorityVersion,
	}
	if location := req.Query.GetClientLocation(); location != nil {
		route.Location = &placement.Coordinates{Latitude: location.Latitude, Longitude: location.Longitude}
	}
	return route
}

// decide evaluates the route and reports the selected node's outcome with the
// expiry of the evidence behind it. With nodeVerdict set, an eligible node is
// accepted whether or not it ranks among the choices; otherwise the node must
// be one of the route's choices.
func (gate *PlacementPolicyGate) decide(ctx context.Context, req *placementpb.PreparePlacementRequest, route balancer.PlacementRouteRequest, nodeVerdict bool) (PlacementPolicyValidation, time.Time, error) {
	router := gate.Router
	router.Now = gate.now
	evaluated, err := router.Evaluate(ctx, route)
	if err != nil && !errors.Is(err, balancer.ErrPlacementUnavailable) {
		return PlacementPolicyValidation{}, time.Time{}, err
	}
	var result PlacementPolicyValidation
	for _, choice := range evaluated.Decision.Choices {
		if choice.ClusterID == req.ClusterId && choice.NodeID == req.NodeId {
			result.Choice = choice
			result.Outcome = placementpb.PreparationOutcome_PREPARATION_OUTCOME_ACCEPTED
			break
		}
	}
	observationExpiry := evaluated.ExpiresAt
	if result.Outcome != placementpb.PreparationOutcome_PREPARATION_OUTCOME_UNSPECIFIED {
		return result, observationExpiry, nil
	}
	assessment, expiry, known := evaluated.AssessmentFor(req.ClusterId, req.NodeId, gate.now())
	if !known {
		return PlacementPolicyValidation{}, time.Time{}, status.Errorf(codes.Unavailable, "selected destination %s/%s observation is unavailable: %s",
			req.ClusterId, req.NodeId, evaluated.UnassessedReason(req.ClusterId, req.NodeId, gate.now()))
	}
	switch assessment.Reason {
	case placement.Eligible, placement.Selected:
		if !nodeVerdict {
			return PlacementPolicyValidation{}, time.Time{}, status.Errorf(codes.PermissionDenied, "selected destination %s/%s is eligible but not preferred by current placement policy", req.ClusterId, req.NodeId)
		}
		result.Outcome = placementpb.PreparationOutcome_PREPARATION_OUTCOME_ACCEPTED
		result.Choice = placement.Choice{ClusterID: req.ClusterId, NodeID: req.NodeId, GroupID: assessment.GroupID, DistanceKM: assessment.DistanceKM}
	case placement.CapacityFull:
		result.Outcome = placementpb.PreparationOutcome_PREPARATION_OUTCOME_CAPACITY_EXHAUSTED
	case placement.NodeUnavailable:
		result.Outcome = placementpb.PreparationOutcome_PREPARATION_OUTCOME_NODE_UNAVAILABLE
		result.UnavailableDetail = evaluated.UnavailableDetail(req.ClusterId, req.NodeId)
	case placement.NoSourcePath:
		return PlacementPolicyValidation{}, time.Time{}, &NoSourcePathError{ClusterID: req.ClusterId, NodeID: req.NodeId}
	case placement.StaleTelemetry, placement.UnknownCapacity, placement.InvalidMetrics,
		placement.PolicyFactsUnavailable, placement.UnknownOwnership, placement.PriceUnavailable:
		return PlacementPolicyValidation{}, time.Time{}, status.Errorf(codes.Unavailable, "selected destination %s/%s cannot be assessed (%s)", req.ClusterId, req.NodeId, assessment.Reason)
	default:
		return PlacementPolicyValidation{}, time.Time{}, status.Errorf(codes.PermissionDenied, "selected destination %s/%s has no current placement permission (%s)", req.ClusterId, req.NodeId, assessment.Reason)
	}
	return result, expiry, nil
}

func (gate *PlacementPolicyGate) finish(ctx context.Context, result PlacementPolicyValidation) (PlacementPolicyValidation, error) {
	if contextErr := ctx.Err(); contextErr != nil {
		return PlacementPolicyValidation{}, status.FromContextError(contextErr).Err()
	}
	if !gate.now().Before(result.ExpiresAt) {
		return PlacementPolicyValidation{}, status.Error(codes.FailedPrecondition, "placement revalidation expired")
	}
	return result, nil
}

func placementVerb(query *placementpb.CandidateQuery) placement.Verb {
	if query.GetVerb() == placementpb.Verb_VERB_INGEST {
		return placement.Ingest
	}
	return placement.Serve
}

func (gate *PlacementPolicyGate) readPair(ctx context.Context, req *placementpb.PreparePlacementRequest) (localauthority.PlacementPair, error) {
	ctx, cancel := context.WithTimeout(ctx, localauthority.PlacementReadTimeout)
	defer cancel()
	query := req.GetQuery()
	pair, err := gate.Authority.Placement(ctx, query.TenantId, query.ObjectId, query.InternalName)
	if contextErr := ctx.Err(); contextErr != nil {
		return localauthority.PlacementPair{}, status.FromContextError(contextErr).Err()
	}
	return pair, err
}

// errPlacementAuthorityMismatch marks a read whose authority no longer
// matches the request's policy revisions or grants. Admission, which built the
// request from its own read, retries it on the newer snapshot.
var errPlacementAuthorityMismatch = status.Error(codes.FailedPrecondition, "placement authority changed or belongs to another cell")

func (gate *PlacementPolicyGate) readAuthority(ctx context.Context, req *placementpb.PreparePlacementRequest) (balancer.PlacementAuthority, error) {
	pair, err := gate.readPair(ctx, req)
	if err != nil {
		return balancer.PlacementAuthority{}, err
	}
	authority, err := balancer.CompilePlacementAuthority(pair, placementVerb(req.GetQuery()), gate.now())
	if err != nil {
		return balancer.PlacementAuthority{}, err
	}
	if !authority.MatchesQuery(req.GetQuery(), gate.CellID) {
		return balancer.PlacementAuthority{}, errPlacementAuthorityMismatch
	}
	return authority, nil
}

// ingestOwnership uses ownership the caller holds without reading the fence;
// held is bound to the same snapshot rules as a fence read.
func (gate *PlacementPolicyGate) ingestOwnership(ctx context.Context, authority balancer.PlacementAuthority, held PlacementIngestOwnership) (PlacementIngestOwnership, error) {
	if held.Source != "" {
		return held.under(authority)
	}
	return readIngestOwnership(ctx, gate.IngestFence, authority)
}

func (gate *PlacementPolicyGate) now() time.Time {
	if gate.Now != nil {
		return gate.Now().UTC()
	}
	return time.Now().UTC()
}
