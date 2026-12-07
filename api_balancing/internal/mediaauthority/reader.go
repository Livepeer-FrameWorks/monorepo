package mediaauthority

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	placementpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_placement"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/streamident"
	"google.golang.org/protobuf/proto"
)

type Freshness string

const (
	FreshnessValid       Freshness = "valid"
	FreshnessSoftExpired Freshness = "soft_expired"
	FreshnessHardExpired Freshness = "hard_expired"
)

type TenantSnapshot struct {
	Authority    *mediaauthoritypb.TenantAuthority
	Version      int64
	Ready        bool
	IngestReady  bool
	SourceReady  bool
	Freshness    Freshness
	RefreshAfter time.Time
	ValidUntil   time.Time
	// PreviousPlacement is the tenant placement policy set this cell held
	// before Authority raised the placement revision, and PlacementSupersededAt
	// when Authority was applied. Only placement pair reads fill them; nil when
	// the cell held no earlier revision of the same schema.
	PreviousPlacement     *placementpb.PolicySet
	PlacementSupersededAt time.Time
}

func TenantClusterPeers(tenant *mediaauthoritypb.TenantAuthority) []*clusterpeerpb.TenantClusterPeer {
	if tenant == nil {
		return nil
	}
	peers := make([]*clusterpeerpb.TenantClusterPeer, 0, len(tenant.GetEffectiveClusterGrants()))
	for _, grant := range tenant.GetEffectiveClusterGrants() {
		if grant == nil {
			continue
		}
		role := "subscribed"
		if grant.GetClusterId() == tenant.GetPreferredClusterId() {
			role = "preferred"
		} else if grant.GetClusterId() == tenant.GetOfficialClusterId() {
			role = "official"
		}
		peers = append(peers, &clusterpeerpb.TenantClusterPeer{
			ClusterId: grant.GetClusterId(), ClusterType: grant.GetClusterType(), ClusterClass: grant.GetClusterClass(), DeploymentModel: grant.GetDeploymentModel(),
			OwnerTenantId: grant.GetOwnerTenantId(), AccessLevel: grant.GetAccessLevel(), AccessActive: true,
			SubscriptionStatus: grant.GetSubscriptionStatus(), AccessSource: grant.GetAccessSource(), AccessExpiresAt: grant.GetExpiresAt(), ResourceLimits: grant.GetResourceLimits(),
			AllowPrivatePullSources: grant.GetAllowPrivatePullSources(), ControlCellId: grant.GetControlCellId(),
			EligibleServingCellIds: append([]string(nil), grant.GetEligibleServingCellIds()...), Role: role,
		})
	}
	return peers
}

// RoutingClusterPeers overlays local runtime reachability onto signed grants.
// The returned slice is health-filtered routing input. TenantClusterPeers is
// the separate stable authority projection used by access checks and promotion.
func (s *Store) RoutingClusterPeers(tenant *mediaauthoritypb.TenantAuthority, localClusterID string) []*clusterpeerpb.TenantClusterPeer {
	if tenant == nil {
		return nil
	}
	localClusterID = strings.TrimSpace(localClusterID)
	peers := TenantClusterPeers(tenant)
	out := make([]*clusterpeerpb.TenantClusterPeer, 0, len(peers))
	for _, raw := range peers {
		if raw == nil {
			continue
		}
		peer := proto.CloneOf(raw)
		clusterID := strings.TrimSpace(peer.GetClusterId())
		switch {
		case clusterID != "" && (clusterID == localClusterID || (s != nil && s.servedCluster != nil && s.servedCluster(clusterID))):
			// The cell's own physical cluster, or a virtual cluster this cell
			// serves (a tenant's private edge): local, no peer address needed.
			peer.HealthStatus = "healthy"
		case s != nil && s.runtimePeers != nil && s.runtimePeers.IsPeerConnected(clusterID):
			addr := strings.TrimSpace(s.runtimePeers.GetPeerAddr(clusterID))
			if addr == "" {
				continue
			}
			peer.HealthStatus = "healthy"
			peer.FoghornGrpcAddr = addr
		default:
			continue
		}
		if clusterID == strings.TrimSpace(tenant.GetPreferredClusterId()) {
			peer.Role = "preferred"
		} else if clusterID == strings.TrimSpace(tenant.GetOfficialClusterId()) {
			peer.Role = "official"
		} else {
			peer.Role = "subscribed"
		}
		out = append(out, peer)
	}
	return out
}

type MediaObjectSnapshot struct {
	Authority   *mediaauthoritypb.MediaObjectAuthority
	AuthorityID string
	Version     int64
	// ParentVersion is captured in the same database snapshot as the object.
	ParentVersion int64
	Ready         bool
	IngestReady   bool
	SourceReady   bool
	Freshness     Freshness
	RefreshAfter  time.Time
	ValidUntil    time.Time
}

// TenantForObject rejects a pair assembled across a tenant update. In
// particular, a revival must not make an older object snapshot usable again.
func (s *Store) TenantForObject(ctx context.Context, object MediaObjectSnapshot) (TenantSnapshot, error) {
	tenant, err := s.Tenant(ctx, object.Authority.GetTenantId())
	if err == nil && tenant.Version != object.ParentVersion {
		tenant, err = s.recheckObjectParent(ctx, object, tenant)
	}
	return tenant, err
}

func (s *Store) TenantSourceForObject(ctx context.Context, object MediaObjectSnapshot) (TenantSnapshot, error) {
	tenant, err := s.TenantSource(ctx, object.Authority.GetTenantId())
	if err == nil && tenant.Version != object.ParentVersion {
		tenant, err = s.recheckObjectParent(ctx, object, tenant)
	}
	return tenant, err
}

// A routine parent renewal may land between the two reads. Recheck the same
// object version locally; a changed object or revival barrier still fails closed.
func (s *Store) recheckObjectParent(
	ctx context.Context, object MediaObjectSnapshot, tenant TenantSnapshot,
) (TenantSnapshot, error) {
	return s.recheckObjectParentFrom(ctx, s.db, object, tenant)
}

func (s *Store) recheckObjectParentFrom(
	ctx context.Context, db foghorndb.DBTX, object MediaObjectSnapshot, tenant TenantSnapshot,
) (TenantSnapshot, error) {
	current, err := s.mediaObjectByInternalNameFrom(ctx, db, object.Authority.GetInternalName())
	if err != nil || current.AuthorityID != object.AuthorityID || current.Version != object.Version ||
		current.ParentVersion != tenant.Version || current.Freshness == FreshnessHardExpired {
		tenant.Freshness = FreshnessHardExpired
	}
	var readErr *authorityStoreReadError
	if errors.As(err, &readErr) {
		return tenant, err
	}
	return tenant, nil
}

func (s *Store) MediaObjectByPublishingCredential(ctx context.Context, credential string) (MediaObjectSnapshot, error) {
	if credential == "" {
		return MediaObjectSnapshot{}, errors.New("publishing credential is required")
	}
	row, err := foghorndb.New(s.db).GetLocalMediaObjectAuthorityByPublishingCredential(ctx, sharedauthority.PublishingCredentialDigest(credential))
	if err != nil {
		return MediaObjectSnapshot{}, err
	}
	snapshot, err := decodeMediaObjectSnapshot(row.Payload, row.PayloadSha256, row.AuthorityID, row.AuthorityVersion, false, row.RefreshAfter, row.ValidUntil, s.now().UTC())
	snapshot.IngestReady = row.LocalIngestReady
	snapshot.ParentVersion = row.TenantAuthorityVersion
	snapshot.Freshness = s.fencedFreshness(snapshot.Freshness, "media_object", snapshot.AuthorityID, row.WithheldByTenantRevival)
	s.observeFreshness(snapshot.Freshness, AuthorityLookup{AuthorityID: snapshot.AuthorityID})
	return snapshot, err
}

func (s *Store) Tenant(ctx context.Context, tenantID string) (TenantSnapshot, error) {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return TenantSnapshot{}, errors.New("tenant ID is required")
	}
	row, err := foghorndb.New(s.db).GetLocalTenantAuthority(ctx, tenantID)
	if err != nil {
		return TenantSnapshot{}, err
	}
	return s.tenantSnapshot(tenantID, row)
}

func (s *Store) tenantSnapshot(tenantID string, row foghorndb.GetLocalTenantAuthorityRow) (TenantSnapshot, error) {
	snapshot := TenantSnapshot{
		Version: row.AuthorityVersion, Ready: row.LocalReadReady, IngestReady: row.LocalIngestReady,
		SourceReady: row.LocalSourceReady, Freshness: authorityFreshness(s.now().UTC(), row.RefreshAfter, row.ValidUntil),
		RefreshAfter: row.RefreshAfter, ValidUntil: row.ValidUntil,
	}
	snapshot.Freshness = s.fencedFreshness(snapshot.Freshness, "tenant", tenantID, false)
	s.observeFreshness(snapshot.Freshness, AuthorityLookup{TenantID: tenantID})
	payload := &mediaauthoritypb.TenantAuthority{}
	if err := verifyStoredPayload(row.Payload, row.PayloadSha256); err != nil {
		return snapshot, err
	}
	if err := (proto.UnmarshalOptions{DiscardUnknown: false}).Unmarshal(row.Payload, payload); err != nil {
		return snapshot, fmt.Errorf("decode local tenant authority: %w", err)
	}
	if payload.GetTenantId() != tenantID {
		return snapshot, errors.New("local tenant authority identity mismatch")
	}
	snapshot.Authority = payload
	return snapshot, nil
}

// ReadPair is a media object's read authority and its tenant's, read together.
type ReadPair struct {
	Object MediaObjectSnapshot
	Tenant TenantSnapshot
	// TenantErr is what TenantForObject returns for Object.
	TenantErr error
}

// ReadPairByInternalName reads the object authority for internalName and its tenant authority in
// one statement, so both come from one database snapshot and a trigger pays one round trip. The
// result is what MediaObjectByInternalName followed by TenantForObject return. An object whose
// payload names another tenant than its projection row takes the separate tenant read.
func (s *Store) ReadPairByInternalName(ctx context.Context, internalName string) (ReadPair, error) {
	internalName = stripRuntimePrefix(internalName)
	if internalName == "" {
		return ReadPair{}, errors.New("internal name is required")
	}
	row, err := foghorndb.New(s.db).GetLocalReadAuthorityPairByInternalName(ctx, internalName)
	if err != nil {
		return ReadPair{}, err
	}
	return s.readPairSnapshot(ctx, row)
}

// ReadPairByPlaybackID keeps object and tenant validation in the same database snapshot.
func (s *Store) ReadPairByPlaybackID(ctx context.Context, playbackID string) (ReadPair, error) {
	playbackID = strings.TrimSpace(playbackID)
	if playbackID == "" {
		return ReadPair{}, errors.New("playback ID is required")
	}
	row, err := foghorndb.New(s.db).GetLocalReadAuthorityPairByPlaybackID(ctx, playbackID)
	if err != nil {
		return ReadPair{}, err
	}
	return s.readPairSnapshot(ctx, foghorndb.GetLocalReadAuthorityPairByInternalNameRow(row))
}

func (s *Store) readPairSnapshot(ctx context.Context, row foghorndb.GetLocalReadAuthorityPairByInternalNameRow) (ReadPair, error) {
	object, err := decodeMediaObjectSnapshot(row.Payload, row.PayloadSha256, row.AuthorityID, row.AuthorityVersion, row.LocalReadReady, row.RefreshAfter, row.ValidUntil, s.now().UTC())
	object.ParentVersion = row.TenantAuthorityVersion
	object.Freshness = s.fencedFreshness(object.Freshness, "media_object", object.AuthorityID, row.WithheldByTenantRevival)
	s.observeFreshness(object.Freshness, AuthorityLookup{AuthorityID: object.AuthorityID})
	pair := ReadPair{Object: object}
	if err != nil {
		return pair, err
	}
	tenantID := object.Authority.GetTenantId()
	switch {
	case tenantID != row.TenantID:
		pair.Tenant, pair.TenantErr = s.TenantForObject(ctx, object)
		return pair, nil
	case !row.TenantFound:
		pair.TenantErr = sql.ErrNoRows
		return pair, nil
	}
	pair.Tenant, pair.TenantErr = s.tenantSnapshot(tenantID, foghorndb.GetLocalTenantAuthorityRow{
		Payload: row.TenantPayload, PayloadSha256: row.TenantPayloadSha256,
		RefreshAfter: row.TenantRefreshAfter.Time, ValidUntil: row.TenantValidUntil.Time,
		AuthorityVersion: row.TenantAuthorityVersion, LocalReadReady: row.TenantReadReady,
		LocalIngestReady: row.TenantIngestReady, LocalSourceReady: row.TenantSourceReady,
	})
	if pair.TenantErr == nil && pair.Tenant.Version != object.ParentVersion {
		pair.Tenant, pair.TenantErr = s.recheckObjectParent(ctx, object, pair.Tenant)
	}
	return pair, nil
}

func (s *Store) MediaObjectByPlaybackID(ctx context.Context, playbackID string) (MediaObjectSnapshot, error) {
	playbackID = strings.TrimSpace(playbackID)
	if playbackID == "" {
		return MediaObjectSnapshot{}, errors.New("playback ID is required")
	}
	row, err := foghorndb.New(s.db).GetLocalMediaObjectAuthorityByPlaybackID(ctx, playbackID)
	if err != nil {
		return MediaObjectSnapshot{}, err
	}
	snapshot, err := decodeMediaObjectSnapshot(row.Payload, row.PayloadSha256, row.AuthorityID, row.AuthorityVersion, row.LocalReadReady, row.RefreshAfter, row.ValidUntil, s.now().UTC())
	snapshot.ParentVersion = row.TenantAuthorityVersion
	snapshot.Freshness = s.fencedFreshness(snapshot.Freshness, "media_object", snapshot.AuthorityID, row.WithheldByTenantRevival)
	s.observeFreshness(snapshot.Freshness, AuthorityLookup{AuthorityID: snapshot.AuthorityID})
	return snapshot, err
}

func (s *Store) MediaObjectByInternalName(ctx context.Context, internalName string) (MediaObjectSnapshot, error) {
	return s.mediaObjectByInternalNameFrom(ctx, s.db, internalName)
}

func (s *Store) mediaObjectByInternalNameFrom(ctx context.Context, db foghorndb.DBTX, internalName string) (MediaObjectSnapshot, error) {
	internalName = stripRuntimePrefix(internalName)
	if internalName == "" {
		return MediaObjectSnapshot{}, errors.New("internal name is required")
	}
	row, err := foghorndb.New(db).GetLocalMediaObjectAuthorityByInternalName(ctx, internalName)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return MediaObjectSnapshot{}, err
		}
		return MediaObjectSnapshot{}, &authorityStoreReadError{cause: err}
	}
	snapshot, err := decodeMediaObjectSnapshot(row.Payload, row.PayloadSha256, row.AuthorityID, row.AuthorityVersion, row.LocalReadReady, row.RefreshAfter, row.ValidUntil, s.now().UTC())
	snapshot.ParentVersion = row.TenantAuthorityVersion
	snapshot.Freshness = s.fencedFreshness(snapshot.Freshness, "media_object", snapshot.AuthorityID, row.WithheldByTenantRevival)
	s.observeFreshness(snapshot.Freshness, AuthorityLookup{AuthorityID: snapshot.AuthorityID})
	return snapshot, err
}

func (s *Store) MediaObjectSourceByInternalName(ctx context.Context, internalName string) (MediaObjectSnapshot, error) {
	internalName = stripRuntimePrefix(internalName)
	if internalName == "" {
		return MediaObjectSnapshot{}, errors.New("internal name is required")
	}
	row, err := foghorndb.New(s.db).GetLocalMediaObjectSourceAuthorityByInternalName(ctx, internalName)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return MediaObjectSnapshot{}, err
		}
		return MediaObjectSnapshot{}, &authorityStoreReadError{cause: err}
	}
	snapshot, err := decodeMediaObjectSnapshot(row.Payload, row.PayloadSha256, row.AuthorityID, row.AuthorityVersion, false, row.RefreshAfter, row.ValidUntil, s.now().UTC())
	snapshot.SourceReady = row.LocalSourceReady
	snapshot.ParentVersion = row.TenantAuthorityVersion
	snapshot.Freshness = s.fencedFreshness(snapshot.Freshness, "media_object", snapshot.AuthorityID, row.WithheldByTenantRevival)
	s.observeFreshness(snapshot.Freshness, AuthorityLookup{AuthorityID: snapshot.AuthorityID})
	return snapshot, err
}

// authorityStoreReadError separates an unavailable store from an invalid stored projection.
type authorityStoreReadError struct{ cause error }

func (e *authorityStoreReadError) Error() string {
	return "read local authority store: " + e.cause.Error()
}
func (e *authorityStoreReadError) Unwrap() error { return e.cause }

// IsStoreReadError reports that the store could not be read, so the error says
// nothing about what it holds.
func IsStoreReadError(err error) bool {
	var readErr *authorityStoreReadError
	return errors.As(err, &readErr)
}

func (s *Store) TenantSource(ctx context.Context, tenantID string) (TenantSnapshot, error) {
	return s.tenantSourceFrom(ctx, s.db, tenantID)
}

func (s *Store) tenantSourceFrom(ctx context.Context, db foghorndb.DBTX, tenantID string) (TenantSnapshot, error) {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return TenantSnapshot{}, errors.New("tenant ID is required")
	}
	row, err := foghorndb.New(db).GetLocalTenantSourceAuthority(ctx, tenantID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return TenantSnapshot{}, err
		}
		return TenantSnapshot{}, &authorityStoreReadError{cause: err}
	}
	snapshot := TenantSnapshot{Version: row.AuthorityVersion, SourceReady: row.LocalSourceReady, Freshness: authorityFreshness(s.now().UTC(), row.RefreshAfter, row.ValidUntil), RefreshAfter: row.RefreshAfter, ValidUntil: row.ValidUntil}
	snapshot.Freshness = s.fencedFreshness(snapshot.Freshness, "tenant", tenantID, false)
	s.observeFreshness(snapshot.Freshness, AuthorityLookup{TenantID: tenantID})
	payload := &mediaauthoritypb.TenantAuthority{}
	if err := verifyStoredPayload(row.Payload, row.PayloadSha256); err != nil {
		return snapshot, err
	}
	if err := (proto.UnmarshalOptions{DiscardUnknown: false}).Unmarshal(row.Payload, payload); err != nil {
		return snapshot, fmt.Errorf("decode local tenant source authority: %w", err)
	}
	if payload.GetTenantId() != tenantID {
		return snapshot, errors.New("local tenant source authority identity mismatch")
	}
	snapshot.Authority = payload
	return snapshot, nil
}

func decodeMediaObjectSnapshot(payloadBytes, payloadDigest []byte, authorityID string, version int64, ready bool, refreshAfter, validUntil, now time.Time) (MediaObjectSnapshot, error) {
	snapshot := MediaObjectSnapshot{
		AuthorityID:  authorityID,
		Version:      version,
		Ready:        ready,
		Freshness:    authorityFreshness(now, refreshAfter, validUntil),
		RefreshAfter: refreshAfter,
		ValidUntil:   validUntil,
	}
	payload := &mediaauthoritypb.MediaObjectAuthority{}
	if err := verifyStoredPayload(payloadBytes, payloadDigest); err != nil {
		return snapshot, err
	}
	if err := (proto.UnmarshalOptions{DiscardUnknown: false}).Unmarshal(payloadBytes, payload); err != nil {
		return snapshot, fmt.Errorf("decode local media-object authority: %w", err)
	}
	snapshot.Authority = payload
	return snapshot, nil
}

func verifyStoredPayload(payload, expectedDigest []byte) error {
	digest := sha256.Sum256(payload)
	if len(expectedDigest) != sha256.Size || subtle.ConstantTimeCompare(digest[:], expectedDigest) != 1 {
		return errors.New("local media authority payload digest mismatch")
	}
	return nil
}

func (s *Store) MarkMediaObjectLocalReadReady(ctx context.Context, tenantID, authorityID string, version int64) (bool, error) {
	rows, err := foghorndb.New(s.db).MarkMediaObjectAuthorityLocalReadReady(ctx, foghorndb.MarkMediaObjectAuthorityLocalReadReadyParams{
		TenantID: strings.TrimSpace(tenantID), AuthorityID: strings.TrimSpace(authorityID), AuthorityVersion: version,
	})
	if rows == 1 {
		s.forgetLocalReadiness(tenantID, authorityID)
	}
	return rows == 1, err
}

func (s *Store) MarkMediaObjectLocalIngestReady(ctx context.Context, tenantID, authorityID string, version int64) (bool, error) {
	rows, err := foghorndb.New(s.db).MarkMediaObjectAuthorityLocalIngestReady(ctx, foghorndb.MarkMediaObjectAuthorityLocalIngestReadyParams{
		TenantID: strings.TrimSpace(tenantID), AuthorityID: strings.TrimSpace(authorityID), AuthorityVersion: version,
	})
	if rows == 1 {
		s.forgetLocalReadiness(tenantID, authorityID)
	}
	return rows == 1, err
}

func (s *Store) MarkMediaObjectLocalSourceReady(ctx context.Context, tenantID, authorityID string, version int64) (bool, error) {
	rows, err := foghorndb.New(s.db).MarkMediaObjectAuthorityLocalSourceReady(ctx, foghorndb.MarkMediaObjectAuthorityLocalSourceReadyParams{
		TenantID: strings.TrimSpace(tenantID), AuthorityID: strings.TrimSpace(authorityID), AuthorityVersion: version,
	})
	if rows == 1 {
		s.forgetLocalReadiness(tenantID, authorityID)
	}
	return rows == 1, err
}

func (s *Store) MarkPlaybackPairLocalReadReady(ctx context.Context, tenantID string, tenantVersion int64, authorityID string, objectVersion int64) (bool, error) {
	stage := "begin"
	err := database.WithRetryablePostgresTxWithHook(ctx, s.db, nil, func(error, int) { stage = "begin" }, func(tx *sql.Tx) error {
		stage = "body"
		queries := foghorndb.New(tx)
		tenantRows, err := queries.MarkTenantAuthorityLocalReadReady(ctx, foghorndb.MarkTenantAuthorityLocalReadReadyParams{
			TenantID: strings.TrimSpace(tenantID), AuthorityVersion: tenantVersion,
		})
		if err != nil || tenantRows != 1 {
			return fmt.Errorf("promote tenant local read: rows=%d: %w", tenantRows, err)
		}
		objectRows, err := queries.MarkMediaObjectAuthorityLocalReadReady(ctx, foghorndb.MarkMediaObjectAuthorityLocalReadReadyParams{
			TenantID: strings.TrimSpace(tenantID), AuthorityID: strings.TrimSpace(authorityID), AuthorityVersion: objectVersion,
		})
		if err != nil || objectRows != 1 {
			return fmt.Errorf("promote media-object local read: rows=%d: %w", objectRows, err)
		}
		stage = "commit"
		return nil
	})
	switch {
	case err == nil:
		s.forgetLocalReadiness(tenantID, "")
		return true, nil
	case stage == "begin":
		return false, fmt.Errorf("begin local-read promotion: %w", err)
	case stage == "commit":
		return false, fmt.Errorf("commit local-read promotion: %w", err)
	default:
		return false, err
	}
}

func (s *Store) MarkIngestPairLocalReady(ctx context.Context, tenantID string, tenantVersion int64, authorityID string, objectVersion int64) (bool, error) {
	stage := "begin"
	err := database.WithRetryablePostgresTxWithHook(ctx, s.db, nil, func(error, int) { stage = "begin" }, func(tx *sql.Tx) error {
		stage = "body"
		queries := foghorndb.New(tx)
		tenantRows, err := queries.MarkTenantAuthorityLocalIngestReady(ctx, foghorndb.MarkTenantAuthorityLocalIngestReadyParams{
			TenantID: strings.TrimSpace(tenantID), AuthorityVersion: tenantVersion,
		})
		if err != nil || tenantRows != 1 {
			return fmt.Errorf("promote tenant local ingest: rows=%d: %w", tenantRows, err)
		}
		objectRows, err := queries.MarkMediaObjectAuthorityLocalIngestReady(ctx, foghorndb.MarkMediaObjectAuthorityLocalIngestReadyParams{
			TenantID: strings.TrimSpace(tenantID), AuthorityID: strings.TrimSpace(authorityID), AuthorityVersion: objectVersion,
		})
		if err != nil || objectRows != 1 {
			return fmt.Errorf("promote media-object local ingest: rows=%d: %w", objectRows, err)
		}
		stage = "commit"
		return nil
	})
	switch {
	case err == nil:
		s.forgetLocalReadiness(tenantID, "")
		return true, nil
	case stage == "begin":
		return false, fmt.Errorf("begin local-ingest promotion: %w", err)
	case stage == "commit":
		return false, fmt.Errorf("commit local-ingest promotion: %w", err)
	default:
		return false, err
	}
}

func (s *Store) MarkSourcePairLocalReady(ctx context.Context, tenantID string, tenantVersion int64, authorityID string, objectVersion int64) (bool, error) {
	stage := "begin"
	err := database.WithRetryablePostgresTxWithHook(ctx, s.db, nil, func(error, int) { stage = "begin" }, func(tx *sql.Tx) error {
		stage = "body"
		queries := foghorndb.New(tx)
		tenantRows, err := queries.MarkTenantAuthorityLocalSourceReady(ctx, foghorndb.MarkTenantAuthorityLocalSourceReadyParams{
			TenantID: strings.TrimSpace(tenantID), AuthorityVersion: tenantVersion,
		})
		if err != nil || tenantRows != 1 {
			return fmt.Errorf("promote tenant local source: rows=%d: %w", tenantRows, err)
		}
		objectRows, err := queries.MarkMediaObjectAuthorityLocalSourceReady(ctx, foghorndb.MarkMediaObjectAuthorityLocalSourceReadyParams{
			TenantID: strings.TrimSpace(tenantID), AuthorityID: strings.TrimSpace(authorityID), AuthorityVersion: objectVersion,
		})
		if err != nil || objectRows != 1 {
			return fmt.Errorf("promote media-object local source: rows=%d: %w", objectRows, err)
		}
		stage = "commit"
		return nil
	})
	switch {
	case err == nil:
		s.forgetLocalReadiness(tenantID, "")
		return true, nil
	case stage == "begin":
		return false, fmt.Errorf("begin local-source promotion: %w", err)
	case stage == "commit":
		return false, fmt.Errorf("commit local-source promotion: %w", err)
	default:
		return false, err
	}
}

func authorityFreshness(now, refreshAfter, validUntil time.Time) Freshness {
	if !now.Before(validUntil.UTC()) {
		return FreshnessHardExpired
	}
	if !now.Before(refreshAfter.UTC()) {
		return FreshnessSoftExpired
	}
	return FreshnessValid
}

// stripRuntimePrefix is deliberately narrower than mist.ExtractInternalName: it
// omits "processing+". A chapter artifact is registered with its internal name
// equal to its artifact hash, and the remux job for that same chapter runs as
// "processing+<artifact hash>", so the two namespaces collide on one token.
// Adding the prefix here would let a processing job's input resolve through this
// index to the chapter's own finished output. Do not align the two lists.
func stripRuntimePrefix(value string) string {
	value = strings.TrimSpace(value)
	if binding, ok := streamident.ParseRuntimeBinding(value); ok {
		return binding.InternalName
	}
	for _, prefix := range []string{"live+", "pull+", "vod+", "dvr+"} {
		if strings.HasPrefix(value, prefix) {
			return strings.TrimPrefix(value, prefix)
		}
	}
	return value
}
