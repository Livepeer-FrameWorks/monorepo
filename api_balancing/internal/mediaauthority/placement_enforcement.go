package mediaauthority

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// ReplicaHeartbeatInterval bounds how stale a replica's ledger row can be
	// while it is alive; ReplicaLivenessWindow is the reader's tolerance.
	ReplicaHeartbeatInterval = 15 * time.Second
	ReplicaLivenessWindow    = 60 * time.Second
	replicaLedgerRetention   = 24 * time.Hour
	// replicaAuthorityFeatureLevel is what this binary does with media authority
	// beyond placement. Level 1: accepts 30-day media-object authorities, fetches
	// an authority the cell does not hold, and reports the authorities it
	// decides on. The three ship together because Commodore stops keeping every
	// object in every cell only when a cell does all of them.
	// Level 2 also preserves retained VOD originals during sync and cleanup.
	// Creates that request retention wait until every live replica advertises it.
	replicaAuthorityFeatureLevel = 2
	// ReplicaUpdateFeatureLevel is what this binary does with edge updates.
	// Level 1: each update it sends carries an attempt ID, every update result
	// is saved before it is acknowledged, each Mist package sent is recorded,
	// and every save of an update state raises its row version. Level 2: every
	// node mode write raises node_maintenance.mode_version, memory and Redis
	// take only a higher one, and the update flow writes a mode only over the
	// version it read. Level 3: only the replica that holds a node's
	// connection starts and sends its updates, never relays one, refuses one
	// relayed to it, and stamps each with the connection's update connection
	// ID; it saves a Mist failure that Helmsman proved changed nothing and
	// sends that Mist again by itself after a bounded wait; it starts no update
	// over a connection that registered without a usable result queue. Level 4:
	// it completes a Mist update's warm-up only with a passing check of the
	// installed package from a Helmsman that registered as one that checks,
	// and keeps that capability and the node's newest check in node state.
	// Level 5: when it may not connect to the address a node reports, it ends
	// the warm-up on a passing check of the node's own endpoint from a
	// Helmsman that registered as one that checks, made for that update's
	// attempt and release, and keeps that capability and the node's newest
	// check in node state.
	// New edge updates start only while no live replica is below it.
	ReplicaUpdateFeatureLevel = 5
)

// placementEnforced is process state: startup sets it only after the public
// ingest/viewer resolvers, final viewer admission and prepared-source admission
// are all installed. It is never configurable and never cleared.
var placementEnforced atomic.Bool

// SetPlacementEnforced records that this replica enforces schema-2 placement.
func SetPlacementEnforced(ready bool) { placementEnforced.Store(ready) }

// PlacementEnforced reports whether this replica enforces schema-2 placement.
func PlacementEnforced() bool { return placementEnforced.Load() }

// ShadowComparable decides whether a connected admission response may promote
// the local signed pair. Legacy schema-1 pairs compare on legacy facts alone.
// Schema-2 pairs carry policy that connected responses never echo, so they are
// comparable only on a replica that enforces that policy itself.
func ShadowComparable(tenant *mediaauthoritypb.TenantAuthority, object *mediaauthoritypb.MediaObjectAuthority) bool {
	if sharedauthority.LegacyShadowComparable(tenant, object) {
		return true
	}
	return PlacementEnforced() && sharedauthority.PlacementShadowComparable(tenant, object)
}

// CellPlacementCapability is what this replica can attest about its cell from
// shared state: every live replica reads schema 2 and enforces placement.
type CellPlacementCapability struct {
	SupportedSchemaVersions []uint32
	EnforcementReady        bool
	LiveReplicas            int64
	NodePlacementReady      bool
	PublisherAdmissionReady bool
	// Every live replica accepts 30-day media-object authorities, and every live
	// replica reports use. Both follow from the replicas' authority feature
	// level; they are separate on the wire because Commodore acts on them
	// separately.
	LongValidityReady bool
	UseReportsReady   bool
}

// CellPlacementCapability reads the replica ledger. A cell with no live rows,
// any live replica below schema 2, any non-enforcing replica, or a local
// process that has not itself installed enforcement is not ready. Node
// placement (schema 3) is attested only when every live replica heartbeats it:
// a replica on an older release rejects node selectors as unknown fields. It is
// a separate flag, never a supported version, because Commodore releases
// without node placement reject version 3 and would mark the cell not ready.
func (s *Store) CellPlacementCapability(ctx context.Context) (CellPlacementCapability, error) {
	if s == nil || s.db == nil {
		return CellPlacementCapability{}, errors.New("media authority store is unavailable")
	}
	row, err := foghorndb.New(s.db).ReadControlCellPlacementCapability(ctx, int32(ReplicaLivenessWindow/time.Second))
	if err != nil {
		return CellPlacementCapability{}, err
	}
	capability := CellPlacementCapability{
		SupportedSchemaVersions: []uint32{sharedauthority.SchemaVersion, sharedauthority.PlacementSchemaVersion},
		LiveReplicas:            row.LiveReplicas,
		NodePlacementReady:      row.LiveReplicas > 0 && row.MinSchemaVersion >= int32(sharedauthority.NodePlacementSchemaVersion),
		PublisherAdmissionReady: row.LiveReplicas > 0 && row.MinSchemaVersion >= int32(sharedauthority.PublisherAdmissionSchemaVersion),
		LongValidityReady:       row.LiveReplicas > 0 && row.MinAuthorityFeatureLevel >= 1,
		UseReportsReady:         row.LiveReplicas > 0 && row.MinAuthorityFeatureLevel >= 1,
	}
	capability.EnforcementReady = PlacementEnforced() && row.LiveReplicas > 0 && row.AllEnforced &&
		row.MinSchemaVersion >= int32(sharedauthority.PlacementSchemaVersion)
	return capability, nil
}

// Proto is the wire attestation, nil when the replica count cannot be
// represented; Commodore reads a nil attestation as no answer.
func (c CellPlacementCapability) Proto() *foghornpb.MediaCellPlacementCapability {
	if c.LiveReplicas < 0 || c.LiveReplicas > 1<<20 {
		return nil
	}
	return &foghornpb.MediaCellPlacementCapability{
		SupportedSchemaVersions: slices.Clone(c.SupportedSchemaVersions),
		EnforcementReady:        c.EnforcementReady,
		LiveReplicas:            uint32(c.LiveReplicas),
		NodePlacementReady:      c.NodePlacementReady,
		PublisherAdmissionReady: c.PublisherAdmissionReady,
		LongValidityReady:       c.LongValidityReady,
		UseReportsReady:         c.UseReportsReady,
	}
}

func (c CellPlacementCapability) equal(other CellPlacementCapability) bool {
	return slices.Equal(c.SupportedSchemaVersions, other.SupportedSchemaVersions) &&
		c.EnforcementReady == other.EnforcementReady && c.LiveReplicas == other.LiveReplicas &&
		c.NodePlacementReady == other.NodePlacementReady && c.PublisherAdmissionReady == other.PublisherAdmissionReady && c.LongValidityReady == other.LongValidityReady &&
		c.UseReportsReady == other.UseReportsReady
}

// CellCapabilityPush sends the cell's attestation to Commodore.
type CellCapabilityPush func(context.Context, CellPlacementCapability) error

const (
	// capabilityReportRefresh bounds how long Commodore goes without hearing an
	// unchanged attestation, and how often a Commodore without the report RPC
	// is asked again.
	capabilityReportRefresh = 5 * time.Minute
	// capabilityReportRetry is the wait after a failed push. At startup the
	// push fails until Commodore is connected and can discover this cell's
	// Foghorn, and readiness should land as soon as both hold.
	capabilityReportRetry = 2 * time.Second
)

// CellCapabilityReporter decides, after each heartbeat, whether the cell's
// attestation goes to Commodore: on the first beat, on every change, and at
// least every capabilityReportRefresh. A failed push is retried after
// capabilityReportRetry, and at once when Nudge reports that Commodore
// connected. Commodore answering Unimplemented has no report RPC; it keeps
// learning through its probe, and is asked again only every
// capabilityReportRefresh.
type CellCapabilityReporter struct {
	push   CellCapabilityPush
	logger logging.Logger
	nudges chan struct{}
	read   func(context.Context) (CellPlacementCapability, error)

	// Owned by the heartbeat goroutine.
	last        CellPlacementCapability
	reported    bool
	unsupported bool
	failing     bool
	at          time.Time
}

// NewCellCapabilityReporter returns a reporter that pushes through push.
func NewCellCapabilityReporter(push CellCapabilityPush, logger logging.Logger) *CellCapabilityReporter {
	return &CellCapabilityReporter{push: push, logger: logger, nudges: make(chan struct{}, 1)}
}

// Nudge asks for a report attempt now, outside the heartbeat cadence. It is
// called when Commodore (re)connects; an attestation already delivered and
// unchanged is not sent again.
func (r *CellCapabilityReporter) Nudge() {
	if r == nil {
		return
	}
	select {
	case r.nudges <- struct{}{}:
	default:
	}
}

// report returns whether a push failed and should be retried soon.
func (r *CellCapabilityReporter) report(ctx context.Context, now time.Time) (retry bool) {
	if r == nil || r.push == nil || r.read == nil {
		return false
	}
	capability, err := r.read(ctx)
	if err != nil {
		// No attestation is better than a guessed one; the next beat reads again.
		return false
	}
	stale := now.Sub(r.at) >= capabilityReportRefresh
	if r.reported && !stale && (r.unsupported || capability.equal(r.last)) {
		return false
	}
	err = r.push(ctx, capability)
	switch {
	case err == nil:
		if r.failing && r.logger != nil {
			r.logger.Info("Cell placement capability reported to Commodore")
		}
		r.last, r.reported, r.unsupported, r.failing, r.at = capability, true, false, false, now
		return false
	case status.Code(err) == codes.Unimplemented:
		r.reported, r.unsupported, r.failing, r.at = true, true, false, now
		return false
	default:
		if !r.failing && r.logger != nil {
			r.logger.WithError(err).Warn("Cell placement capability report failed; retrying")
		}
		r.reported, r.failing = false, true
		return true
	}
}

// RecordReplicaHeartbeat writes this replica's current capability into the
// shared ledger. The enforcement flag is read at write time, so a replica that
// installs enforcement after its first heartbeat corrects itself on the next.
func (s *Store) RecordReplicaHeartbeat(ctx context.Context, replicaID, release string) error {
	if s == nil || s.db == nil {
		return errors.New("media authority store is unavailable")
	}
	replicaID = strings.TrimSpace(replicaID)
	if replicaID == "" || len(replicaID) > 255 {
		return errors.New("replica identity is required")
	}
	return foghorndb.New(s.db).UpsertControlReplicaHeartbeat(ctx, foghorndb.UpsertControlReplicaHeartbeatParams{
		ReplicaID: replicaID, ReleaseVersion: strings.TrimSpace(release),
		PlacementSchemaVersion: int32(sharedauthority.PublisherAdmissionSchemaVersion), PlacementEnforced: PlacementEnforced(),
		AuthorityFeatureLevel: replicaAuthorityFeatureLevel, UpdateFeatureLevel: ReplicaUpdateFeatureLevel,
	})
}

// RunReplicaHeartbeat writes immediately, then on every interval until ctx ends.
// Stale rows older than the retention window are pruned opportunistically; a
// row inside the liveness window but past its heartbeat only delays attestation.
// After each beat the cell's attestation, as the capability probe would answer
// it, goes to the reporter when it is due; a nil reporter leaves Commodore to
// its probe and authority acknowledgements. The first beat records this
// replica's enforcement, so a cell whose replicas all enforce attests readiness
// on that beat's report.
func (s *Store) RunReplicaHeartbeat(ctx context.Context, replicaID, release string, reporter *CellCapabilityReporter, logger logging.Logger) {
	ticker := time.NewTicker(ReplicaHeartbeatInterval)
	defer ticker.Stop()
	var nudges chan struct{}
	if reporter != nil {
		reporter.read = s.CellPlacementCapability
		nudges = reporter.nudges
	}
	// nil while no retry is pending.
	var retry <-chan time.Time
	report := func() {
		reportCtx, cancel := context.WithTimeout(ctx, ReplicaHeartbeatInterval)
		defer cancel()
		retry = nil
		if reporter.report(reportCtx, time.Now()) {
			retry = time.After(capabilityReportRetry)
		}
	}
	beat := func() {
		beatCtx, cancel := context.WithTimeout(ctx, ReplicaHeartbeatInterval)
		defer cancel()
		if err := s.RecordReplicaHeartbeat(beatCtx, replicaID, release); err != nil && logger != nil {
			logger.WithError(err).Warn("Control replica heartbeat failed; cell placement attestation may lapse")
		}
		report()
	}
	beat()
	pruneEvery := replicaLedgerRetention / ReplicaHeartbeatInterval
	var ticks time.Duration
	for {
		select {
		case <-ctx.Done():
			return
		case <-nudges:
			report()
		case <-retry:
			report()
		case <-ticker.C:
			beat()
			ticks++
			if ticks%pruneEvery != 0 {
				continue
			}
			pruneCtx, cancel := context.WithTimeout(ctx, ReplicaHeartbeatInterval)
			_, err := foghorndb.New(s.db).DeleteStaleControlReplicas(pruneCtx, int32(replicaLedgerRetention/time.Second))
			cancel()
			if err != nil && logger != nil {
				logger.WithError(err).Warn("Control replica ledger prune failed")
			}
		}
	}
}

// promotePlacementReadiness marks a placement-schema authority locally ready on
// apply. Commodore only issues schema 2 or 3 to a cell after that cell attested it,
// so an enforcing replica has already proven what shadow comparison proves for
// schema 1. Promotion at apply avoids the bootstrap deadlock where routing needs a
// ready pair before any connected admission could have compared it.
func promotePlacementReadiness(ctx context.Context, queries *foghorndb.Queries, verified *sharedauthority.Verified) error {
	if !PlacementEnforced() || verified == nil || !sharedauthority.IsPlacementSchema(verifiedPlacementSchema(verified)) {
		return nil
	}
	version := int64(verified.Envelope.GetAuthorityVersion())
	if tenant := verified.Tenant; tenant != nil {
		tenantID := tenant.GetTenantId()
		if _, err := queries.MarkTenantAuthorityLocalReadReady(ctx, foghorndb.MarkTenantAuthorityLocalReadReadyParams{TenantID: tenantID, AuthorityVersion: version}); err != nil {
			return err
		}
		if _, err := queries.MarkTenantAuthorityLocalIngestReady(ctx, foghorndb.MarkTenantAuthorityLocalIngestReadyParams{TenantID: tenantID, AuthorityVersion: version}); err != nil {
			return err
		}
		_, err := queries.MarkTenantAuthorityLocalSourceReady(ctx, foghorndb.MarkTenantAuthorityLocalSourceReadyParams{TenantID: tenantID, AuthorityVersion: version})
		return err
	}
	object := verified.MediaObject
	if object == nil {
		return nil
	}
	tenantID, authorityID := object.GetTenantId(), verified.Envelope.GetAuthorityId()
	if _, err := queries.MarkMediaObjectAuthorityLocalReadReady(ctx, foghorndb.MarkMediaObjectAuthorityLocalReadReadyParams{TenantID: tenantID, AuthorityID: authorityID, AuthorityVersion: version}); err != nil {
		return err
	}
	if _, err := queries.MarkMediaObjectAuthorityLocalIngestReady(ctx, foghorndb.MarkMediaObjectAuthorityLocalIngestReadyParams{TenantID: tenantID, AuthorityID: authorityID, AuthorityVersion: version}); err != nil {
		return err
	}
	_, err := queries.MarkMediaObjectAuthorityLocalSourceReady(ctx, foghorndb.MarkMediaObjectAuthorityLocalSourceReadyParams{TenantID: tenantID, AuthorityID: authorityID, AuthorityVersion: version})
	return err
}
