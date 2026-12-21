package middleware

import (
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	sharedmw "github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/serviceevents"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenants"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// UsageTrackerConfig configures the usage tracker
type UsageTrackerConfig struct {
	// Decklog client for sending batches
	Decklog decklog.Interface
	// Logger for usage tracking events
	Logger logging.Logger
	// FlushInterval is how often to flush aggregates (default: 30 seconds)
	FlushInterval time.Duration
	// RetryLimit is how many times to retry a failed batch before dropping (default: 3).
	RetryLimit int
	// SourceNode identifies this Gateway instance
	SourceNode string
	// ServiceTenantID is the owning tenant for this service's cluster
	ServiceTenantID string
	// DenialRefKey keys the pseudonyms of authorization denial records.
	DenialRefKey []byte
	// TargetOwners classifies the targets of refused operations. Without it
	// no record names an owner class.
	TargetOwners *DenialTargetOwners
}

// UsageTracker aggregates API request metrics and periodically flushes to Decklog
type UsageTracker struct {
	config          UsageTrackerConfig
	aggregates      sync.Map // map[aggregateKey]*aggregate
	stopCh          chan struct{}
	wg              sync.WaitGroup
	serviceTenantID atomic.Value
	failedMu        sync.Mutex
	failedBatches   []failedBatch

	authFailuresMu sync.Mutex
	authFailures   map[authFailureKey]*authFailureAggregate

	denials authorizationDenials
}

// authFailureKey is one row of api_auth_failure_batch: a coarse client
// network, the Bridge route, and the reason.
type authFailureKey struct {
	IPPrefix string
	Surface  string
	Reason   string
}

type authFailureAggregate struct {
	Count     uint32
	FirstSeen int64
	LastSeen  int64
}

// maxAuthFailureKeys bounds the distinct rows one flush window holds; a
// caller spraying from many networks cannot grow the map without limit.
// Further networks are counted under an empty prefix.
const maxAuthFailureKeys = 4096

type failedBatch struct {
	event          *ipcpb.ServiceEvent
	aggregateCount int
	attempts       int
}

// aggregateKey uniquely identifies an aggregate bucket
type aggregateKey struct {
	TenantID      string
	AuthType      string
	OperationType string
	OperationName string
	// RootFields is the root-field signature: sorted, distinct names joined
	// by commas (GraphQL field names cannot contain one).
	RootFields string
}

// rootFieldSignature returns the sorted, distinct, non-empty root field names
// joined by commas.
func rootFieldSignature(rootFields []string) string {
	if len(rootFields) == 0 {
		return ""
	}
	names := make([]string, 0, len(rootFields))
	for _, name := range rootFields {
		if name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return strings.Join(slices.Compact(names), ",")
}

func rootFieldsFromSignature(signature string) []string {
	if signature == "" {
		return nil
	}
	return strings.Split(signature, ",")
}

// GraphQLRootFields returns the root field names (not aliases) the operation
// in ctx selects once fragments and @skip/@include are applied. Introspection
// fields are omitted: they are not API surface.
func GraphQLRootFields(ctx context.Context) []string {
	if !graphql.HasOperationContext(ctx) {
		return nil
	}
	opCtx := graphql.GetOperationContext(ctx)
	if opCtx == nil || opCtx.Operation == nil {
		return nil
	}
	var rootType string
	switch opCtx.Operation.Operation {
	case ast.Query:
		rootType = "Query"
	case ast.Mutation:
		rootType = "Mutation"
	case ast.Subscription:
		rootType = "Subscription"
	default:
		return nil
	}
	fields := graphql.CollectFields(opCtx, opCtx.Operation.SelectionSet, []string{rootType})
	names := make([]string, 0, len(fields))
	for _, field := range fields {
		if !strings.HasPrefix(field.Name, "__") {
			names = append(names, field.Name)
		}
	}
	return names
}

// aggregate holds the accumulated metrics for a bucket
type aggregate struct {
	mu              sync.Mutex
	RequestCount    uint32
	ErrorCount      uint32
	GraphQLErrors   uint32
	TotalDurationMs uint64
	TotalComplexity uint32
	Classes         APIErrorClasses
	UserHashes      map[uint64]struct{}
	TokenHashes     map[uint64]struct{}
	FirstSeenAt     int64
}

// NewUsageTracker creates a new usage tracker
func NewUsageTracker(config UsageTrackerConfig) *UsageTracker {
	if config.FlushInterval <= 0 {
		config.FlushInterval = 30 * time.Second
	}
	if config.RetryLimit <= 0 {
		config.RetryLimit = 3
	}
	if config.SourceNode == "" {
		config.SourceNode = "bridge-unknown"
	}

	ut := &UsageTracker{
		config: config,
		stopCh: make(chan struct{}),
	}
	if config.ServiceTenantID != "" {
		ut.serviceTenantID.Store(config.ServiceTenantID)
	}

	// Start the flush goroutine
	ut.wg.Add(1)
	go ut.flushLoop()

	if config.Logger != nil {
		config.Logger.WithFields(logging.Fields{
			"flush_interval": config.FlushInterval,
			"retry_limit":    config.RetryLimit,
			"source_node":    config.SourceNode,
		}).Info("Usage tracker started")
	}

	return ut
}

// SetServiceTenantID updates the owning tenant ID for emitted service events.
func (ut *UsageTracker) SetServiceTenantID(tenantID string) {
	if tenantID != "" {
		ut.serviceTenantID.Store(tenantID)
	}
}

// Stop gracefully shuts down the usage tracker
func (ut *UsageTracker) Stop() {
	close(ut.stopCh)
	ut.wg.Wait()

	// Final flush
	ut.flush()

	if ut.config.Logger != nil {
		ut.config.Logger.Info("Usage tracker stopped")
	}
}

// flushLoop periodically flushes aggregates to Decklog
func (ut *UsageTracker) flushLoop() {
	defer ut.wg.Done()

	ticker := time.NewTicker(ut.config.FlushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			ut.flush()
		case <-ut.stopCh:
			return
		}
	}
}

// flush sends all aggregates to Decklog and resets counters
func (ut *UsageTracker) flush() {
	if ut.config.Decklog == nil {
		if ut.config.Logger != nil {
			ut.config.Logger.Warn("Skipping usage flush: Decklog client unavailable")
		}
		return
	}
	// Skip flush if service tenant ID not yet set (Quartermaster bootstrap may still be in progress)
	v := ut.serviceTenantID.Load()
	tenantID, _ := v.(string)
	if tenantID == "" {
		if ut.config.Logger != nil {
			ut.config.Logger.Debug("Skipping usage flush: service tenant ID not yet set")
		}
		return
	}

	ut.retryFailedBatches()
	ut.flushAuthFailures()
	// Last, so owner lookups never delay the usage batch.
	defer ut.flushAuthorizationDenials(tenantID)

	// Collect all aggregates
	var aggregates []*ipcpb.APIRequestAggregate

	ut.aggregates.Range(func(keyI, valueI interface{}) bool {
		key := keyI.(aggregateKey) //nolint:errcheck // type guaranteed by sync.Map usage
		agg := valueI.(*aggregate) //nolint:errcheck // type guaranteed by sync.Map usage

		// Lock and extract values, then reset
		agg.mu.Lock()
		if agg.RequestCount == 0 {
			agg.mu.Unlock()
			return true // Skip empty buckets
		}

		userHashes := make([]uint64, 0, len(agg.UserHashes))
		for h := range agg.UserHashes {
			userHashes = append(userHashes, h)
		}
		tokenHashes := make([]uint64, 0, len(agg.TokenHashes))
		for h := range agg.TokenHashes {
			tokenHashes = append(tokenHashes, h)
		}

		protoAgg := &ipcpb.APIRequestAggregate{
			TenantId:             key.TenantID,
			AuthType:             key.AuthType,
			OperationType:        key.OperationType,
			OperationName:        key.OperationName,
			RequestCount:         agg.RequestCount,
			ErrorCount:           agg.ErrorCount,
			GraphqlErrorCount:    agg.GraphQLErrors,
			TotalDurationMs:      agg.TotalDurationMs,
			TotalComplexity:      agg.TotalComplexity,
			UserHashes:           userHashes,
			TokenHashes:          tokenHashes,
			Timestamp:            agg.FirstSeenAt,
			RootFields:           rootFieldsFromSignature(key.RootFields),
			NotFoundCount:        agg.Classes.NotFound,
			ForbiddenCount:       agg.Classes.Forbidden,
			InvalidArgumentCount: agg.Classes.InvalidArgument,
			UnauthenticatedCount: agg.Classes.Unauthenticated,
		}

		// Reset counters after snapshotting so a failed send can be retried.
		agg.RequestCount = 0
		agg.ErrorCount = 0
		agg.GraphQLErrors = 0
		agg.TotalDurationMs = 0
		agg.TotalComplexity = 0
		agg.Classes = APIErrorClasses{}
		agg.UserHashes = nil
		agg.TokenHashes = nil
		agg.FirstSeenAt = 0
		agg.mu.Unlock()

		aggregates = append(aggregates, protoAgg)
		return true
	})

	if len(aggregates) == 0 {
		return // Nothing to flush
	}

	// Build batch payload
	batch := &ipcpb.APIRequestBatch{
		Timestamp:  time.Now().Unix(),
		SourceNode: ut.config.SourceNode,
		Aggregates: aggregates,
	}

	// The event ID is minted here, once: a retry after a lost acknowledgement
	// carries the same ID, and Periscope keys api_requests rows on it.
	event := &ipcpb.ServiceEvent{
		EventId:   newEventID(),
		EventType: "api_request_batch",
		Timestamp: timestamppb.New(time.Unix(batch.GetTimestamp(), 0)),
		Source:    "bridge",
		TenantId:  tenantID,
		Payload:   &ipcpb.ServiceEvent_ApiRequestBatch{ApiRequestBatch: batch},
	}

	if err := ut.sendServiceEvent(event, len(aggregates)); err != nil {
		ut.enqueueFailedBatch(event, len(aggregates))
	}
}

// RecordAuthFailure counts one rejected public API call under the caller's
// coarse network (IPv4 /24, IPv6 /48), never its address.
func (ut *UsageTracker) RecordAuthFailure(clientIP, surface, reason string) {
	if ut == nil {
		return
	}
	at := time.Now().Unix()
	key := authFailureKey{IPPrefix: sharedmw.IPAuditPrefix(clientIP), Surface: surface, Reason: reason}
	ut.authFailuresMu.Lock()
	defer ut.authFailuresMu.Unlock()
	if ut.authFailures == nil {
		ut.authFailures = make(map[authFailureKey]*authFailureAggregate)
	}
	agg, ok := ut.authFailures[key]
	if !ok && len(ut.authFailures) >= maxAuthFailureKeys {
		key.IPPrefix = ""
		agg, ok = ut.authFailures[key]
	}
	if !ok {
		agg = &authFailureAggregate{FirstSeen: at}
		ut.authFailures[key] = agg
	}
	agg.Count++
	agg.LastSeen = at
}

// flushAuthFailures sends the window's auth failures as one platform-scoped
// api_auth_failure_batch. A failed send is retried with the usage batches.
func (ut *UsageTracker) flushAuthFailures() {
	ut.authFailuresMu.Lock()
	pending := ut.authFailures
	ut.authFailures = nil
	ut.authFailuresMu.Unlock()
	if len(pending) == 0 {
		return
	}
	aggregates := make([]*ipcpb.APIAuthFailureAggregate, 0, len(pending))
	for key, agg := range pending {
		aggregates = append(aggregates, &ipcpb.APIAuthFailureAggregate{
			IpPrefix: key.IPPrefix, Surface: key.Surface, Reason: key.Reason,
			Count: agg.Count, FirstSeen: agg.FirstSeen, LastSeen: agg.LastSeen,
		})
	}
	sort.Slice(aggregates, func(i, j int) bool {
		a, b := aggregates[i], aggregates[j]
		if a.IpPrefix != b.IpPrefix {
			return a.IpPrefix < b.IpPrefix
		}
		if a.Surface != b.Surface {
			return a.Surface < b.Surface
		}
		return a.Reason < b.Reason
	})
	batch := &ipcpb.APIAuthFailureBatch{
		Timestamp:  time.Now().Unix(),
		SourceNode: ut.config.SourceNode,
		Aggregates: aggregates,
	}
	event := &ipcpb.ServiceEvent{
		EventId:   newEventID(),
		EventType: serviceevents.APIAuthFailureBatch,
		Timestamp: timestamppb.New(time.Unix(batch.GetTimestamp(), 0)),
		Source:    "bridge",
		Payload:   &ipcpb.ServiceEvent_ApiAuthFailureBatch{ApiAuthFailureBatch: batch},
	}
	if err := ut.sendServiceEvent(event, len(aggregates)); err != nil {
		ut.enqueueFailedBatch(event, len(aggregates))
	}
}

// newEventID returns a UUIDv7, or "" if the random source fails; the Decklog
// client then stamps one per attempt.
func newEventID() string {
	id, err := uuid.NewV7()
	if err != nil {
		return ""
	}
	return id.String()
}

func (ut *UsageTracker) enqueueFailedBatch(event *ipcpb.ServiceEvent, aggregateCount int) {
	if ut.config.Decklog == nil || event == nil {
		return
	}

	ut.failedMu.Lock()
	ut.failedBatches = append(ut.failedBatches, failedBatch{
		event:          event,
		aggregateCount: aggregateCount,
		// attempts counts retry attempts already performed (not the initial send)
		attempts: 0,
	})
	ut.failedMu.Unlock()
}

func (ut *UsageTracker) retryFailedBatches() {
	if ut.config.Decklog == nil {
		return
	}

	ut.failedMu.Lock()
	pending := ut.failedBatches
	ut.failedBatches = nil
	ut.failedMu.Unlock()

	if len(pending) == 0 {
		return
	}

	var remaining []failedBatch
	for _, batch := range pending {
		if err := ut.sendServiceEvent(batch.event, batch.aggregateCount); err != nil {
			batch.attempts++
			if batch.attempts <= ut.config.RetryLimit {
				remaining = append(remaining, batch)
				continue
			}
			if ut.config.Logger != nil {
				ut.config.Logger.WithFields(logging.Fields{
					"event_type":      batch.event.GetEventType(),
					"event_id":        batch.event.GetEventId(),
					"aggregate_count": batch.aggregateCount,
					"attempts":        batch.attempts,
				}).Error("Dropping service event after retries")
			}
		}
	}

	if len(remaining) > 0 {
		ut.failedMu.Lock()
		ut.failedBatches = append(ut.failedBatches, remaining...)
		ut.failedMu.Unlock()
	}
}

func (ut *UsageTracker) sendServiceEvent(event *ipcpb.ServiceEvent, aggregateCount int) error {
	if ut.config.Decklog == nil || event == nil {
		return nil
	}

	if err := ut.config.Decklog.SendServiceEvent(event); err != nil {
		if ut.config.Logger != nil {
			ut.config.Logger.WithFields(logging.Fields{
				"event_type":      event.GetEventType(),
				"aggregate_count": aggregateCount,
				"error":           err,
			}).Error("Failed to send service event to Decklog (service_events)")
		}
		return err
	}

	if ut.config.Logger != nil {
		ut.config.Logger.WithFields(logging.Fields{
			"event_type":      event.GetEventType(),
			"aggregate_count": aggregateCount,
		}).Debug("Sent service event to Decklog (service_events)")
	}

	return nil
}

// Record records a single API request. rootFields are the GraphQL root field
// names the request resolved; requests with different signatures aggregate
// separately. A request counts once toward the error count when it failed or
// returned any GraphQL error; graphqlErrors is the number of GraphQL errors
// in its response, and classes counts its errors by public error class.
func (ut *UsageTracker) Record(startedAt time.Time, tenantID, authType, opType, opName string, rootFields []string, userID string, tokenHash uint64, durationMs uint64, complexity uint32, failed bool, graphqlErrors uint32, classes APIErrorClasses) {
	key := aggregateKey{
		TenantID:      tenantID,
		AuthType:      authType,
		OperationType: opType,
		OperationName: opName,
		RootFields:    rootFieldSignature(rootFields),
	}

	// Get or create aggregate
	aggI, _ := ut.aggregates.LoadOrStore(key, &aggregate{})
	agg := aggI.(*aggregate) //nolint:errcheck // type guaranteed by sync.Map usage

	agg.mu.Lock()
	if agg.RequestCount == 0 {
		agg.FirstSeenAt = startedAt.Unix()
	}
	agg.RequestCount++
	agg.TotalDurationMs += durationMs
	agg.TotalComplexity += complexity
	if failed || graphqlErrors > 0 {
		agg.ErrorCount++
	}
	agg.GraphQLErrors += graphqlErrors
	agg.Classes.add(classes)
	if userID != "" {
		userHash := hashIdentifier(userID)
		if userHash != 0 {
			if agg.UserHashes == nil {
				agg.UserHashes = make(map[uint64]struct{})
			}
			agg.UserHashes[userHash] = struct{}{}
		}
	}
	if tokenHash != 0 {
		if agg.TokenHashes == nil {
			agg.TokenHashes = make(map[uint64]struct{})
		}
		agg.TokenHashes[tokenHash] = struct{}{}
	}
	agg.mu.Unlock()
}

// UsageTrackerMiddleware creates a Gin middleware that records API requests
// This should be placed AFTER auth middleware (needs tenant_id) and AFTER GraphQL processing
func UsageTrackerMiddleware(tracker *UsageTracker) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()

		// Process request
		c.Next()

		// Skip tracking for demo mode requests (no useful observability data)
		if IsDemoMode(c.Request.Context()) {
			return
		}

		// Extract metrics after request completes. A WebSocket upgrade returns
		// here only when the socket closes, so its elapsed time is the
		// subscription's lifetime, not request handling: it counts as a request
		// with no duration.
		duration := time.Since(start).Milliseconds()
		if c.IsWebsocket() {
			duration = 0
		}

		// Get tenant ID from context
		tenantID := ""
		if tid, exists := c.Get(string(ctxkeys.KeyTenantID)); exists {
			if s, ok := tid.(string); ok {
				tenantID = s
			}
		}
		if tenantID == "" {
			tenantID = tenants.AnonymousTenantID.String()
		}

		// Determine auth type
		authType := "anonymous"
		if v, ok := c.Get(string(ctxkeys.KeyAuthType)); ok {
			if s, ok := v.(string); ok && s != "" {
				authType = s
			}
		} else if _, exists := c.Get(string(ctxkeys.KeyJWTToken)); exists {
			authType = "jwt"
		} else if _, exists := c.Get(string(ctxkeys.KeyAPIToken)); exists {
			authType = "api_token"
		} else if _, exists := c.Get(string(ctxkeys.KeyWalletAddr)); exists {
			authType = "wallet"
		}

		userID := ""
		if v, ok := c.Get(string(ctxkeys.KeyUserID)); ok {
			if s, ok := v.(string); ok {
				userID = s
			}
		}
		var tokenHash uint64
		if v, ok := c.Get(string(ctxkeys.KeyAPITokenHash)); ok {
			switch t := v.(type) {
			case uint64:
				tokenHash = t
			case uint32:
				tokenHash = uint64(t)
			case int64:
				if t > 0 {
					tokenHash = uint64(t)
				}
			case int:
				if t > 0 {
					tokenHash = uint64(t)
				}
			}
		}

		// Get GraphQL operation info from Gin context (set in gqlgen hooks), fallback to gqlgen context.
		opType := "unknown"
		opName := ""
		complexity := uint32(0)

		if v, ok := c.Get(string(ctxkeys.KeyGraphQLOperationType)); ok {
			if s, ok := v.(string); ok && s != "" {
				opType = s
			}
		}
		if v, ok := c.Get(string(ctxkeys.KeyGraphQLOperationName)); ok {
			if s, ok := v.(string); ok {
				opName = s
			}
		}

		if graphql.HasOperationContext(c.Request.Context()) {
			if opCtx := graphql.GetOperationContext(c.Request.Context()); opCtx.Operation != nil {
				if opType == "unknown" {
					opType = string(opCtx.Operation.Operation)
				}
				if opName == "" {
					opName = opCtx.Operation.Name
				}
			}
		}

		if v, ok := c.Get(string(ctxkeys.KeyGraphQLComplexity)); ok {
			switch t := v.(type) {
			case int:
				if t > 0 {
					complexity = uint32(t)
				}
			case int32:
				if t > 0 {
					complexity = uint32(t)
				}
			case int64:
				if t > 0 {
					complexity = uint32(t)
				}
			case uint32:
				complexity = t
			case uint64:
				if t > 0 {
					complexity = uint32(t)
				}
			}
		} else if graphql.HasOperationContext(c.Request.Context()) {
			if stats := extension.GetComplexityStats(c.Request.Context()); stats != nil {
				complexity = uint32(stats.Complexity)
			}
		}

		var graphqlErrors uint32
		if v, ok := c.Get(string(ctxkeys.KeyGraphQLErrorCount)); ok {
			switch t := v.(type) {
			case int:
				if t > 0 {
					graphqlErrors = uint32(t)
				}
			case int32:
				if t > 0 {
					graphqlErrors = uint32(t)
				}
			case int64:
				if t > 0 {
					graphqlErrors = uint32(t)
				}
			case uint32:
				graphqlErrors = t
			case uint64:
				if t > 0 {
					graphqlErrors = uint32(t)
				}
			}
		}
		failed := len(c.Errors) > 0 || c.Writer.Status() >= 400
		classes := HTTPErrorClasses(c.Writer.Status())
		if v, ok := c.Get(string(ctxkeys.KeyGraphQLErrorClasses)); ok {
			if graphQLClasses, isClasses := v.(APIErrorClasses); isClasses {
				classes = graphQLClasses
			}
		}

		var rootFields []string
		if v, ok := c.Get(string(ctxkeys.KeyGraphQLRootFields)); ok {
			if fields, isList := v.([]string); isList {
				rootFields = fields
			}
		} else if graphql.HasOperationContext(c.Request.Context()) {
			rootFields = GraphQLRootFields(c.Request.Context())
		}

		// Record the request
		tracker.Record(start, tenantID, authType, opType, opName, rootFields, userID, tokenHash, uint64(duration), complexity, failed, graphqlErrors, classes)
	}
}
