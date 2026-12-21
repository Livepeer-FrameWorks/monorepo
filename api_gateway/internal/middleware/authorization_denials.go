package middleware

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"frameworks/api_gateway/internal/clients"

	"github.com/99designs/gqlgen/graphql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	pkgclients "github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/serviceevents"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenants"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Bounds on the refusals one flush window records. Writes and reads have
// separate budgets, so failing reads cannot displace the record of refused
// writes. What exceeds a bound is counted per tenant instead.
const (
	maxDenialsPerWindow       = 5000
	maxTenantWritesPerWindow  = 300
	maxTenantReadsPerWindow   = 100
	maxDenialsPerServiceEvent = 500

	denialOwnerLookupParallelism = 8
	denialOwnerLookupTimeout     = 5 * time.Second
)

// RefusalResult is how a refused operation was answered.
type RefusalResult string

const (
	RefusalNone     RefusalResult = ""
	RefusalDenied   RefusalResult = "denied"
	RefusalNotFound RefusalResult = "not_found"
)

// Refusal is the server's own view of one refused operation.
type Refusal struct {
	Result RefusalResult
	// ByService is set when an owning service refused, not Bridge's own
	// permission check.
	ByService bool
}

// Ownership classes of a refusal's target.
const (
	targetOwn         = "own"
	targetOtherTenant = "other_tenant"
	targetPlatform    = "platform"
	targetUnknown     = "unknown"
	targetNone        = "none"
)

type targetKind string

const (
	targetKindNode    targetKind = "node"
	targetKindCluster targetKind = "cluster"
	targetKindMedia   targetKind = "media"
	targetKindTenant  targetKind = "tenant"
	// targetKindOther has no ownership lookup.
	targetKindOther targetKind = "other"
)

// DenialTarget is the resource a refused operation named. ID is held in
// memory only until the window is flushed.
type DenialTarget struct {
	kind targetKind
	id   string
	// rowID marks an ID that may be a clip or recording row UUID, which
	// Commodore's identifier catalog does not index.
	rowID bool
}

type pendingDenial struct {
	record    *ipcpb.AuthorizationDenial
	target    DenialTarget
	byService bool
}

type denialBudget struct {
	writes, reads  int
	dropped        uint32
	firstDroppedAt time.Time
}

type authorizationDenials struct {
	mu      sync.Mutex
	pending []pendingDenial
	tenants map[string]*denialBudget
}

// targetArguments maps an argument name, lower-cased without underscores, to
// the kind of resource it names. The first entry present in a call wins, so
// the resource acted on outranks the ones it refers to.
var targetArguments = []struct {
	name string
	kind targetKind
}{
	{"nodeid", targetKindNode},
	{"clusterid", targetKindCluster},
	{"controlclusterid", targetKindCluster},
	{"streamid", targetKindMedia},
	{"vodassetid", targetKindMedia},
	{"clipid", targetKindMedia},
	{"dvrrecordingid", targetKindMedia},
	{"dvrid", targetKindMedia},
	{"playbackid", targetKindMedia},
	{"contentid", targetKindMedia},
	{"id", ""},
	{"targetid", ""},
	{"endpointid", targetKindOther},
	{"deliveryid", targetKindOther},
	{"subscriptionid", targetKindOther},
	{"inviteid", targetKindOther},
	{"incidentid", targetKindOther},
	{"conversationid", targetKindOther},
	{"uploadid", targetKindOther},
	{"walletid", targetKindOther},
	{"keyid", targetKindOther},
	{"kid", targetKindOther},
	{"invoiceid", targetKindOther},
	{"topupid", targetKindOther},
	{"requestid", targetKindOther},
	{"tenantid", targetKindTenant},
}

// DenialTargetFromArguments finds the resource an operation names in its
// arguments, or in its input object.
func DenialTargetFromArguments(action string, args map[string]any) DenialTarget {
	named := map[string]string{}
	collect := func(values map[string]any) {
		for name, value := range values {
			if id, ok := value.(string); ok && strings.TrimSpace(id) != "" {
				key := strings.ToLower(strings.ReplaceAll(name, "_", ""))
				if _, seen := named[key]; !seen {
					named[key] = strings.TrimSpace(id)
				}
			}
		}
	}
	collect(args)
	for _, name := range []string{"input", "scope"} {
		if nested, ok := args[name].(map[string]any); ok {
			collect(nested)
		}
	}
	for _, argument := range targetArguments {
		id := named[argument.name]
		if id == "" {
			continue
		}
		target := NewDenialTarget(action, string(argument.kind), id)
		switch argument.name {
		case "clipid", "dvrid", "dvrrecordingid", "playbackid", "contentid":
			target.rowID = true
		}
		return target
	}
	return DenialTarget{}
}

// NewDenialTarget names a target by a raw or global ID. An empty kind is read
// from the global ID's type, or else from the action.
func NewDenialTarget(action, kind, id string) DenialTarget {
	k := targetKind(kind)
	indexed := k == targetKindMedia
	if typ, raw, ok := globalid.Decode(id); ok && globalid.IsKnownType(typ) {
		id = raw
		if k == "" {
			switch typ {
			case globalid.TypeInfrastructureNode:
				k = targetKindNode
			case globalid.TypeCluster:
				k = targetKindCluster
			case globalid.TypeStream, globalid.TypeClip, globalid.TypeVodAsset:
				k, indexed = targetKindMedia, typ != globalid.TypeClip
			default:
				k = targetKindOther
			}
		}
	}
	if k == "" {
		k = targetKindOfAction(action)
	}
	return DenialTarget{kind: k, id: id, rowID: k == targetKindMedia && !indexed}
}

// targetKindOfAction reads the kind of an untyped "id" from an action that
// acts on the resource itself, such as deleteStream or get_cluster.
func targetKindOfAction(action string) targetKind {
	name := action[strings.LastIndex(action, ":")+1:]
	name = strings.ToLower(strings.ReplaceAll(name, "_", ""))
	for _, suffix := range []struct {
		name string
		kind targetKind
	}{
		{"stream", targetKindMedia}, {"streamkey", targetKindMedia}, {"clip", targetKindMedia}, {"dvr", targetKindMedia},
		{"vodasset", targetKindMedia}, {"vodoriginal", targetKindMedia}, {"mediaretention", targetKindMedia},
		{"mediadownload", targetKindMedia}, {"vodoriginaldownload", targetKindMedia}, {"mediaretentionoverride", targetKindMedia},
		{"cluster", targetKindCluster}, {"node", targetKindNode}, {"tenant", targetKindTenant},
	} {
		if strings.HasSuffix(name, suffix.name) {
			return suffix.kind
		}
	}
	return targetKindOther
}

// ClassifyRefusal reports how an operation that returned err was refused.
// typed is the name of the error type it returned as data, or "".
func ClassifyRefusal(err error, typed string, observed codes.Code) Refusal {
	service := Refusal{Result: RefusalNone, ByService: true}
	switch observed {
	case codes.PermissionDenied:
		service.Result = RefusalDenied
	case codes.NotFound:
		service.Result = RefusalNotFound
	default:
		service.ByService = false
	}
	switch {
	case service.Result == RefusalDenied:
		return service
	case typed == "AuthError", errors.Is(err, ErrForbidden), errors.Is(err, auth.ErrUnauthenticated), status.Code(err) == codes.PermissionDenied:
		return Refusal{Result: RefusalDenied}
	case typed == "NotFoundError", errors.Is(err, ErrNotFound), status.Code(err) == codes.NotFound:
		return Refusal{Result: RefusalNotFound, ByService: service.ByService}
	}
	return service
}

// AuthorizationDenialFields records each refused GraphQL root field, one
// record per alias, whether the refusal came back as an error or as a typed
// error in the data.
func AuthorizationDenialFields(tracker *UsageTracker) graphql.FieldMiddleware {
	return func(ctx context.Context, next graphql.Resolver) (any, error) {
		field := graphql.GetFieldContext(ctx)
		if tracker == nil || field == nil || !isRootType(field.Object) || field.Field.Field == nil || strings.HasPrefix(field.Field.Name, "__") {
			return next(ctx)
		}
		observedCtx, observer := pkgclients.WithRefusalObserver(ctx)
		res, err := next(observedCtx)
		typed, empty := errorTypeName(res)
		if err == nil && typed == "" && !empty {
			return res, err
		}
		refusal := ClassifyRefusal(err, typed, observer.Code())
		if refusal.Result == RefusalNone {
			return res, err
		}
		var variables map[string]any
		if graphql.HasOperationContext(ctx) {
			variables = graphql.GetOperationContext(ctx).Variables
		}
		target := DenialTargetFromArguments(field.Field.Name, field.Field.ArgumentMap(variables))
		if err == nil && typed == "" && target.id == "" {
			// An empty answer to a field that names nothing is an absent
			// value, not a refusal.
			return res, err
		}
		tracker.RecordAuthorizationDenial(ctx, field.Field.Name, field.Object == "Mutation", refusal, target)
		return res, err
	}
}

func isRootType(name string) bool {
	return name == "Query" || name == "Mutation" || name == "Subscription"
}

// errorTypeName returns the type name of a result that is one of the schema's
// error types, and whether the result is nil.
func errorTypeName(res any) (name string, empty bool) {
	if res == nil {
		return "", true
	}
	v := reflect.ValueOf(res)
	if v.Kind() != reflect.Pointer {
		return "", false
	}
	if v.IsNil() {
		return "", true
	}
	if name = v.Type().Elem().Name(); strings.HasSuffix(name, "Error") {
		return name, false
	}
	return "", false
}

// RecordAuthorizationDenial records one refused operation of an authenticated
// tenant. action is a name the server resolved, never caller input. The target
// and the caller leave Bridge only as keyed hashes.
func (ut *UsageTracker) RecordAuthorizationDenial(ctx context.Context, action string, write bool, refusal Refusal, target DenialTarget) {
	if ut == nil || refusal.Result == RefusalNone || IsDemoMode(ctx) {
		return
	}
	tenantID, err := uuid.Parse(ctxkeys.GetTenantID(ctx))
	if err != nil || tenantID == uuid.Nil || tenantID == tenants.AnonymousTenantID {
		return
	}
	now := time.Now()
	principalType, principal := denialPrincipal(ctx)
	record := &ipcpb.AuthorizationDenial{
		EventId: newEventID(), OccurredAtMs: now.UnixMilli(), TenantId: tenantID.String(),
		PrincipalType: principalType, PrincipalRef: ut.denialRef("principal", principal),
		Action: action, Result: string(refusal.Result), TargetClass: targetNone,
	}

	d := &ut.denials
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.tenants == nil {
		d.tenants = map[string]*denialBudget{}
	}
	budget := d.tenants[record.TenantId]
	if budget == nil {
		budget = &denialBudget{}
		d.tenants[record.TenantId] = budget
	}
	used, limit := &budget.reads, maxTenantReadsPerWindow
	if write {
		used, limit = &budget.writes, maxTenantWritesPerWindow
	}
	if *used >= limit || len(d.pending) >= maxDenialsPerWindow || record.EventId == "" {
		if budget.dropped == 0 {
			budget.firstDroppedAt = now
		}
		budget.dropped++
		return
	}
	*used++
	d.pending = append(d.pending, pendingDenial{record: record, target: target, byService: refusal.ByService})
}

func denialPrincipal(ctx context.Context) (principalType, principal string) {
	principal = ctxkeys.GetUserID(ctx)
	switch authType := ctxkeys.GetAuthType(ctx); {
	case authType == "api_token":
		if id := ctxkeys.GetAPITokenID(ctx); id != "" {
			principal = id
		}
		return "api_token", principal
	case authType == "wallet":
		if principal == "" {
			principal = strings.ToLower(ctxkeys.GetWalletAddress(ctx))
		}
		return "wallet", principal
	case authType == "service":
		return "service", principal
	case ctxkeys.IsPlatformOperator(ctx):
		return "platform_operator", principal
	}
	return "user_session", principal
}

// denialRef is a stable pseudonym: the same kind and ID always give the same
// value, and without the key it cannot be checked against a guessed ID.
func (ut *UsageTracker) denialRef(kind, id string) string {
	if id == "" || len(ut.config.DenialRefKey) == 0 {
		return ""
	}
	derived := hmac.New(sha256.New, ut.config.DenialRefKey)
	derived.Write([]byte("frameworks/authorization-denial-ref/v1"))
	mac := hmac.New(sha256.New, derived.Sum(nil))
	mac.Write([]byte(kind + "\x00" + id))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

// flushAuthorizationDenials resolves who owns each target, which happens here
// so that a caller cannot time the lookup, and sends the window's records.
func (ut *UsageTracker) flushAuthorizationDenials(platformTenantID string) {
	d := &ut.denials
	d.mu.Lock()
	pending, budgets := d.pending, d.tenants
	d.pending, d.tenants = nil, nil
	d.mu.Unlock()
	if len(budgets) == 0 {
		return
	}

	ut.resolveDenialTargets(pending, platformTenantID)

	var dropped []*ipcpb.AuthorizationDenialsDropped
	for tenantID, budget := range budgets {
		if budget.dropped > 0 {
			dropped = append(dropped, &ipcpb.AuthorizationDenialsDropped{TenantId: tenantID, Count: budget.dropped, FirstAtMs: budget.firstDroppedAt.UnixMilli()})
		}
	}
	slices.SortFunc(dropped, func(a, b *ipcpb.AuthorizationDenialsDropped) int { return strings.Compare(a.TenantId, b.TenantId) })

	for len(pending) > 0 || len(dropped) > 0 {
		n := min(len(pending), maxDenialsPerServiceEvent)
		m := min(len(dropped), maxDenialsPerServiceEvent)
		batch := &ipcpb.AuthorizationDenialBatch{Timestamp: time.Now().Unix(), SourceNode: ut.config.SourceNode, Dropped: dropped[:m]}
		for _, p := range pending[:n] {
			batch.Denials = append(batch.Denials, p.record)
		}
		pending, dropped = pending[n:], dropped[m:]
		event := &ipcpb.ServiceEvent{
			EventId:   newEventID(),
			EventType: serviceevents.AuthorizationDenialBatch,
			Timestamp: timestamppb.New(time.Unix(batch.GetTimestamp(), 0)),
			Source:    "bridge",
			Payload:   &ipcpb.ServiceEvent_AuthorizationDenialBatch{AuthorizationDenialBatch: batch},
		}
		if err := ut.sendServiceEvent(event, n+m); err != nil {
			ut.enqueueFailedBatch(event, n+m)
		}
	}
}

// targetOwner is one resolved target. known is false when no lookup applies or
// the lookup failed.
type targetOwner struct {
	canonicalID string
	tenantID    string
	known       bool
	exists      bool
}

func (ut *UsageTracker) resolveDenialTargets(pending []pendingDenial, platformTenantID string) {
	owners := map[DenialTarget]*targetOwner{}
	for _, p := range pending {
		if p.target.id != "" && owners[p.target] == nil {
			owners[p.target] = &targetOwner{canonicalID: p.target.id}
		}
	}
	if ut.config.TargetOwners != nil {
		ctx, cancel := context.WithTimeout(context.Background(), denialOwnerLookupTimeout)
		defer cancel()
		slots := make(chan struct{}, denialOwnerLookupParallelism)
		var wg sync.WaitGroup
		for target, owner := range owners {
			if target.kind == targetKindOther {
				continue
			}
			slots <- struct{}{}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-slots }()
				if ctx.Err() == nil {
					ut.config.TargetOwners.resolve(ctx, target, owner)
				}
			}()
		}
		wg.Wait()
	}
	for _, p := range pending {
		if p.target.id == "" {
			continue
		}
		owner := owners[p.target]
		record := p.record
		record.TargetRef = ut.denialRef(string(p.target.kind), owner.canonicalID)
		switch {
		case !owner.known:
			record.TargetClass = targetNone
		case !owner.exists:
			record.TargetClass = targetUnknown
			// Services answer a missing and a foreign private resource alike.
			if p.byService {
				record.Result = string(RefusalNotFound)
			}
		case owner.tenantID == record.TenantId:
			record.TargetClass = targetOwn
		default:
			record.TargetClass = targetOtherTenant
			if owner.tenantID == "" || owner.tenantID == platformTenantID || owner.tenantID == tenants.SystemTenantID.String() {
				record.TargetClass = targetPlatform
			}
			record.Result = string(RefusalDenied)
		}
	}
}

// DenialTargetOwners looks up who owns the target of a refused operation, with
// Bridge's service identity. The answer goes to the denial record only.
type DenialTargetOwners struct {
	Clients *clients.ServiceClients
}

func (o *DenialTargetOwners) resolve(ctx context.Context, target DenialTarget, owner *targetOwner) {
	var err error
	switch target.kind {
	case targetKindNode:
		if o.Clients.Quartermaster == nil {
			return
		}
		resp, lookupErr := o.Clients.Quartermaster.GetNodeOwner(ctx, target.id)
		if err = lookupErr; err == nil {
			owner.set(resp.GetNodeId(), resp.GetOwnerTenantId())
		}
	case targetKindCluster:
		if o.Clients.Quartermaster == nil {
			return
		}
		resp, lookupErr := o.Clients.Quartermaster.GetCluster(ctx, target.id)
		if err = lookupErr; err == nil {
			owner.set(resp.GetCluster().GetClusterId(), resp.GetCluster().GetOwnerTenantId())
		}
	case targetKindTenant:
		if o.Clients.Quartermaster == nil {
			return
		}
		resp, lookupErr := o.Clients.Quartermaster.GetTenant(ctx, target.id)
		if err = lookupErr; err == nil {
			if id := resp.GetTenant().GetId(); id != "" {
				owner.set(id, id)
			} else {
				owner.known = true
			}
		}
	case targetKindMedia:
		if o.Clients.Commodore == nil {
			return
		}
		resp, lookupErr := o.Clients.Commodore.ResolveIdentifier(ctx, target.id)
		if err = lookupErr; err == nil {
			if resp.GetFound() {
				canonical := resp.GetArtifactHash()
				if canonical == "" {
					canonical = resp.GetStreamId()
				}
				owner.set(canonical, resp.GetTenantId())
			} else if _, parseErr := uuid.Parse(target.id); parseErr != nil || !target.rowID {
				owner.known = true
			}
		}
	default:
		return
	}
	if status.Code(err) == codes.NotFound {
		owner.known = true
	}
}

func (t *targetOwner) set(canonicalID, tenantID string) {
	t.known, t.exists, t.tenantID = true, true, tenantID
	if canonicalID != "" {
		t.canonicalID = canonicalID
	}
}
