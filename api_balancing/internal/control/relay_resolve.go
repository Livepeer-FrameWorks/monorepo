// Read-through artifact relay resolution.
//
// Helmsman's /internal/artifact/* HTTP relay encodes only (kind, hash,
// ext) in the URL — to serve bytes it needs the durable S3 source,
// optional .dtsh sidecar URLs, and the expected size.
// RelayResolveRequest is the on-demand pull that delivers these.

package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"frameworks/api_balancing/internal/abuse"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/presignurl"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// relayURLTTL is the presigned-URL lifetime Helmsman caches. Picked larger
// than the relay's own refresh window (url_ttl_seconds * 0.8) so a single
// resolve survives normal playback without thrashing.
const relayURLTTL = 1 * time.Hour

// presignExpiryMargin is how long before a presigned URL's signed expiry the
// resolve TTL handed to Helmsman ends. It absorbs clock skew between cells and
// a read that starts just before Helmsman's cache entry lapses.
const presignExpiryMargin = time.Minute

// unsignedPresignResolveTTL caps the resolve TTL for a forwarded storage URL
// whose expiry cannot be read from its query string.
const unsignedPresignResolveTTL = 5 * time.Minute

// presignedResolveTTL is the resolve TTL for a response that carries the given
// presigned URLs: at most ceiling, and ending presignExpiryMargin before the
// earliest expiry signed into them. URLs without a readable SigV4 window cap
// it at unsignedPresignResolveTTL. Zero means Helmsman must not cache the
// resolution.
func presignedResolveTTL(now time.Time, ceiling time.Duration, urls ...string) time.Duration {
	ttl := ceiling
	for _, raw := range urls {
		if raw == "" {
			continue
		}
		exp, ok := presignurl.Expiry(raw)
		if !ok {
			ttl = min(ttl, unsignedPresignResolveTTL)
			continue
		}
		ttl = min(ttl, exp.Sub(now)-presignExpiryMargin)
	}
	// Helmsman reads the TTL in whole seconds; anything shorter is no window.
	if ttl < time.Second {
		return 0
	}
	return ttl.Truncate(time.Second)
}

// processRelayResolveRequest looks up the asset Helmsman is about to
// serve and responds with presigned URLs + metadata. State on the
// response disambiguates SOURCE_MISSING (404 at the relay) and
// FREEZING (503 + Retry-After) from PLAYABLE. Supported asset kinds:
// vod, clip, upload. Finalized DVR chapters resolve as normal VOD
// artifacts (their .mkv has its own foghorn.artifacts row); the
// rolling-DVR surface (dvr+<dvr_internal_name>) plays directly from
// the recording origin and never goes through RelayResolve.
func processRelayResolveRequest(req *ipcpb.RelayResolveRequest, nodeID string, stream ipcpb.HelmsmanControl_ConnectServer, logger logging.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	requestID := req.GetRequestId()
	resp := &ipcpb.RelayResolveResponse{
		RequestId: requestID,
		AssetHash: req.GetAssetHash(),
		State:     ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING,
	}

	switch req.GetAssetKind() {
	case "vod", "clip":
		fillFileArtifactResolve(ctx, req, resp, nodeID, logger)
	case "upload":
		fillUploadResolve(ctx, req, resp, nodeID, logger)
	default:
		resp.Error = fmt.Sprintf("unknown asset_kind %q", req.GetAssetKind())
	}

	sendRelayResolveResponse(stream, resp, logger)
}

// nodeMayServeTenant binds an action on a tenant's durable object (a RelayResolve presigned URL, a thumbnail
// PUT) to the AUTHENTICATED requesting node's identity: it must not be handed to a node that isn't entitled to
// that tenant merely because it knows the artifact hash / stream id. FAIL CLOSED on every unproven case — an
// empty artifact tenant, or an unknown/absent requesting node, is denied.
//
// Authority model: the boundary is the authenticated node → its (server-resolved) virtual cluster, plus the
// Quartermaster cluster↔tenant entitlement — NOT the NodeState.TenantID string. A node may serve a tenant iff
// its cluster is entitled to that tenant per the operation-scoped serve predicate (a platform-shared edge may
// serve any resolved tenant; a dedicated cluster serves its owner + granted peers). It intentionally does not
// confer processing or storage-write authority. NOTE: this adds a (cached) Quartermaster dependency to the serve check where the old node.TenantID
// compare was purely in-memory; a node connected during a QM outage before its cluster resolves fails closed.
func nodeMayServeTenant(nodeID, artifactTenant string) bool {
	if strings.TrimSpace(artifactTenant) == "" {
		return false
	}
	ns := state.DefaultManager().GetNodeState(nodeID)
	if ns == nil {
		return false
	}
	return ClusterServeAccessibleForTenant(ns.ClusterID, artifactTenant)
}

// FreshRelayOrigin returns the most recently seen node that holds the complete
// origin copy of the tenant's artifact and that other nodes may read it from.
// The reader stores and serves those bytes as the tenant's, so a node whose
// registered cluster may not serve the tenant is never a source, whatever its
// row says. requestingNodeID, when set, is never its own source.
func FreshRelayOrigin(ctx context.Context, conn foghorndb.DBTX, tenantID, artifactHash, requestingNodeID string) (foghorndb.ListFreshRelayOriginNodesRow, bool, error) {
	origins, err := foghorndb.New(conn).ListFreshRelayOriginNodes(ctx, foghorndb.ListFreshRelayOriginNodesParams{
		ArtifactHash:     artifactHash,
		RequestingNodeID: requestingNodeID,
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return foghorndb.ListFreshRelayOriginNodesRow{}, false, err
	}
	for _, origin := range origins {
		if nodeMayServeTenant(origin.NodeID, tenantID) {
			return origin, true, nil
		}
	}
	return foghorndb.ListFreshRelayOriginNodesRow{}, false, nil
}

func fillFileArtifactResolve(ctx context.Context, req *ipcpb.RelayResolveRequest, resp *ipcpb.RelayResolveResponse, nodeID string, logger logging.Logger) {
	if db == nil {
		resp.Error = "foghorn not configured for relay resolve"
		return
	}
	// s3Client is checked at the call sites that need it (presigned URL
	// minting in the synced branch, cross-cluster fallback). The
	// peer-relay branch is DB + grant only (no S3) — gating that on
	// s3Client would defeat the no-S3-wait intent.
	row, err := foghorndb.New(db).GetRelayArtifact(ctx, req.GetAssetHash())
	if errors.Is(err, sql.ErrNoRows) {
		// No local row. For vod/clip the front door (STREAM_SOURCE and /play
		// both via the shared resolve→authorize→adopt path) writes the
		// cross-cluster pointer row before any relay GET, so a missing row
		// here means the artifact is genuinely unknown (or adoption failed) —
		// 404. We deliberately do NOT federate by hash from here: RelayResolve
		// has no requesting-tenant context, so it can't enforce the peer
		// allowlist the adopt path enforces. Resolution belongs at the front
		// door, not at byte-serve time.
		return
	}
	if err != nil {
		resp.Error = "db lookup failed"
		logger.WithError(err).WithField("asset_hash", req.GetAssetHash()).Warn("RelayResolve DB lookup failed")
		return
	}
	s3URL, sizeBytes, format, dtshSynced := row.S3Url, row.SizeBytes, row.Format, row.DtshSynced
	streamName, syncStatus := row.StreamInternalName, row.SyncStatus
	originClusterID, storageClusterID := row.OriginClusterID, row.StorageClusterID
	tenantID := row.TenantID
	artifactType := row.ArtifactType
	activeDtshKey := row.ActiveDtshKey
	durableLocal := row.DurableBackendLocal
	// TENANT BINDING: a presigned durable-storage URL is bound to the AUTHENTICATED requesting node's identity.
	// A node dedicated to another tenant must not obtain this tenant's URL merely by knowing the artifact hash.
	// Fail as SOURCE_MISSING (not a distinct error) so the caller learns nothing about the artifact's existence.
	if !nodeMayServeTenant(nodeID, tenantID) {
		logger.WithFields(logging.Fields{"asset_hash": req.GetAssetHash(), "node_id": nodeID, "artifact_tenant": tenantID}).
			Warn("RelayResolve denied: requesting node is not entitled to this artifact's tenant")
		return
	}
	// The size of the current version goes with every answer for a VOD this
	// cluster owns, whatever source it names: a node's whole copy of another
	// size is a previous version, and its relay does not serve it. A pointer
	// to another cluster's artifact does not know that cluster's replaces; the
	// origin cluster's answer carries its size (fillCrossClusterArtifact).
	if artifactType == "vod" && sizeBytes.Valid && sizeBytes.Int64 > 0 && relayPeerCluster(storageClusterID, originClusterID) == "" {
		resp.CurrentSizeBytes = uint64(sizeBytes.Int64)
		// The token of the stored object tells versions of the same size
		// apart; media not stored yet has none, and the size alone decides.
		resp.CurrentObjectVersion = ObjectVersion(row.MediaKey)
	}
	if s3URL == "" {
		// Row was adopted (typically by playback.go's resolveRemoteArtifact)
		// but the bytes aren't on local S3. Two recovery paths apply in
		// order:
		//   1. Local origin node has the canonical file on disk (hot but
		//      unsynced) — serve via a peer-relay grant pointing at that node.
		//   2. Bytes live on a peer cluster — federate via PrepareArtifact.
		// Path (1) covers an artifact finalized here whose S3 sync has not
		// landed. It never names the requester, so when the requester is the
		// only origin (the finalizing node probing the .dtsh it is about to
		// generate) nothing serves it and the answer is SOURCE_MISSING: the
		// relay's 404 is Mist's signal to build the index from its local copy.
		if fillPeerRelayFromLocalOrigin(ctx, req, resp, nodeID, tenantID, sizeBytes, format, streamName, logger) {
			return
		}
		if peerCluster := relayPeerCluster(storageClusterID, originClusterID); peerCluster != "" {
			// nil authorizeRedirect: already-adopted row, allowlist-checked at
			// adopt time; RelayResolve has no requesting-tenant peer set here.
			fillCrossClusterArtifact(ctx, req, resp, logger, nodeID, peerCluster, tenantID, artifactType, nil)
			return
		}
		logger.WithFields(logging.Fields{"asset_hash": req.GetAssetHash(), "node_id": nodeID}).
			Debug("RelayResolve: local-origin artifact has no synced copy and no other fresh origin node")
		return
	}
	// Post-processing race: when a job rewrites an artifact to a new
	// container, format/size/sync_status flip immediately but s3_url
	// keeps pointing at the *original upload* until the new file is
	// durably synced (CompleteMainArtifactSync swaps s3_url and
	// active_object_key with sync_status='synced'). A resolving
	// node without a local processed copy would otherwise stream the
	// stale upload — wrong codec, wrong size, wrong contents. Gate S3
	// authority on sync_status='synced'; anything else falls through to
	// peer-relay fallback then warm-node lookup.
	if !syncStatus.Valid || syncStatus.String != "synced" {
		// Peer-relay fallback: an origin node in this cluster may hold
		// the canonical full file locally even though S3 sync is
		// pending. Hand the requester a node-specific peer URL with an
		// opaque capability grant instead of falling through to 404. When
		// no local origin row qualifies, return empty — the resolver path
		// MUST NOT chain to another peer URL (recursion invariant).
		if fillPeerRelayFromLocalOrigin(ctx, req, resp, nodeID, tenantID, sizeBytes, format, streamName, logger) {
			return
		}
		return
	}

	if s3Client == nil {
		resp.Error = "s3 client not configured"
		return
	}
	// OWNERSHIP GUARD: presign s3_url LOCALLY only when the bytes are provably on THIS cell's backend. Bucket
	// equality alone is NOT ownership (two providers can share a bucket name), so this consults the PERSISTED
	// ownership fact durable_backend_local AND the artifact's ORIGIN: the bytes are local when the row is
	// explicitly marked local, OR its s3_url is under the local bucket AND it is not a federation-adopted pointer
	// (origin is empty/local). A federation-migrated row (remote origin, durable_backend_local=false) routes
	// through the federation contract (fillCrossClusterArtifact / PrepareArtifact) instead of being signed
	// against the wrong provider — even under a shared bucket name. Legacy locally-backed rows that predate
	// durable_backend_local still serve (local bucket + local/empty origin).
	localCluster := strings.TrimSpace(localClusterID)
	origin := strings.TrimSpace(originClusterID.String)
	originIsLocal := origin == "" || (localCluster != "" && origin == localCluster)
	_, localParseErr := s3Client.ParseLocalS3URL(s3URL)
	locallyBacked := durableLocal || (localParseErr == nil && originIsLocal)
	if !locallyBacked {
		if fillPeerRelayFromLocalOrigin(ctx, req, resp, nodeID, tenantID, sizeBytes, format, streamName, logger) {
			return
		}
		if peerCluster := relayPeerCluster(storageClusterID, originClusterID); peerCluster != "" {
			fillCrossClusterArtifact(ctx, req, resp, logger, nodeID, peerCluster, tenantID, artifactType, nil)
		} else {
			logger.WithField("asset_hash", req.GetAssetHash()).Debug("RelayResolve: synced row has a non-local s3_url and no peer cluster; not presigning locally")
		}
		return
	}
	if !relayExtMatchesFormat(req, format.String) {
		logRelayExtMismatch(logger, req, format.String)
		return
	}
	mediaURL, err := GeneratePresignedGETForArtifact(ctx, s3URL)
	if err != nil {
		resp.Error = "mint media presigned"
		logger.WithError(err).Warn("RelayResolve mint media presigned failed")
		return
	}
	resp.State = ipcpb.AssetState_ASSET_STATE_PLAYABLE
	resp.MediaPresignedUrl = mediaURL
	resp.UrlTtlSeconds = int64(relayURLTTL.Seconds())

	if sizeBytes.Valid && sizeBytes.Int64 > 0 {
		resp.ExpectedSizeBytes = uint64(sizeBytes.Int64)
	}
	if format.Valid {
		resp.ContentType = contentTypeForFormat(format.String)
	}

	// The durable .dtsh index is produced ONLY by a server-assigned STAGED publication: uploaded with the media
	// in the freeze attempt, or later by a node that reports has_dtsh → checkAndTriggerDtshSync →
	// TriggerDtshSync; either way HEAD-verify → conditional promotion → active_dtsh_key flip. The relay only
	// ever mints a READ URL: when the index is
	// synced, a GET for the version-addressed key (legacy rows fall back to the co-located <media>.dtsh).
	if dtshSynced {
		if k := strings.TrimSpace(activeDtshKey); k != "" {
			if u, mintErr := generateDtshPresignedGETForKey(k, relayURLTTL); mintErr == nil {
				resp.DtshPresignedGet = u
			}
		} else if u, mintErr := generateDtshPresignedGET(s3URL, relayURLTTL); mintErr == nil {
			resp.DtshPresignedGet = u
		}
	}
	// Clips nest under storage/clips/<stream_internal_name>/<hash>.<ext>
	// when the clip writer knows the source stream; passing the stream
	// name lets the relay probe that path before falling back to flat.
	if streamName.Valid {
		resp.StreamInternalName = streamName.String
	}

	resp.PolicyHint = ipcpb.RelayResolveResponse_CACHE_HINT_PREFER_DISK
}

// relayPeerCluster returns the cluster holding an artifact row's bytes
// (storage redirect first, else origin) when that cluster is another cell's,
// or "" when it is this Foghorn's own cluster or unset. Federation cannot
// prepare an artifact from the cluster that is asking for it.
func relayPeerCluster(storageClusterID, originClusterID sql.NullString) string {
	peer := strings.TrimSpace(storageClusterID.String)
	if peer == "" {
		peer = strings.TrimSpace(originClusterID.String)
	}
	if peer == "" || peer == strings.TrimSpace(GetLocalClusterID()) {
		return ""
	}
	return peer
}

func fillUploadResolve(ctx context.Context, req *ipcpb.RelayResolveRequest, resp *ipcpb.RelayResolveResponse, nodeID string, logger logging.Logger) {
	if db == nil || s3Client == nil {
		resp.Error = "foghorn not configured for relay resolve"
		return
	}
	// Uploaded VOD ingest metadata lives in foghorn.vod_metadata, keyed by
	// the same artifact_hash assigned at multipart-upload finalization.
	row, err := foghorndb.New(db).GetRelayVodMetadata(ctx, req.GetAssetHash())
	s3Key, sizeBytes, tenantID := row.S3Key, row.SizeBytes, row.TenantID
	if err == nil && row.SourceUrl.Valid && row.SourceUrl.String != "" {
		fillImportSourceResolve(req, resp, nodeID, row, logger)
		return
	}
	if req.GetRedirectHost() != "" {
		// Only an import follows redirects; there is nothing to answer for any other upload.
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			resp.Error = "db lookup failed"
			logger.WithError(err).WithField("asset_hash", req.GetAssetHash()).Warn("RelayResolve import redirect lookup failed")
		}
		return
	}
	if errors.Is(err, sql.ErrNoRows) || !s3Key.Valid || s3Key.String == "" {
		// Direct-dial: no local upload metadata. Source artifact for
		// the processing input might be on a peer cluster — federate
		// via Commodore lookup + PrepareArtifact. The fallback authorizes
		// the requesting node against the resolved artifact tenant.
		fillCrossClusterArtifactFromCommodore(ctx, req, resp, nodeID, logger)
		return
	}
	if err != nil {
		resp.Error = "db lookup failed"
		logger.WithError(err).WithField("asset_hash", req.GetAssetHash()).Warn("RelayResolve upload lookup failed")
		return
	}
	// TENANT BINDING (see nodeMayServeTenant): don't hand a tenant's uploaded-VOD URL to a node dedicated to a
	// different tenant. Fail as SOURCE_MISSING (leave state unset) so nothing about the artifact is revealed.
	if !nodeMayServeTenant(nodeID, tenantID.String) {
		logger.WithFields(logging.Fields{"asset_hash": req.GetAssetHash(), "node_id": nodeID, "artifact_tenant": tenantID.String}).
			Warn("RelayResolve upload denied: requesting node is not entitled to this artifact's tenant")
		return
	}
	mediaURL, err := s3Client.GeneratePresignedGET(s3Key.String, relayURLTTL)
	if err != nil {
		resp.Error = "mint upload presigned"
		logger.WithError(err).Warn("RelayResolve mint upload presigned failed")
		return
	}
	resp.State = ipcpb.AssetState_ASSET_STATE_PLAYABLE
	resp.MediaPresignedUrl = mediaURL
	resp.UrlTtlSeconds = int64(relayURLTTL.Seconds())
	resp.PolicyHint = ipcpb.RelayResolveResponse_CACHE_HINT_PREFER_MEM
	if sizeBytes.Valid && sizeBytes.Int64 > 0 {
		resp.ExpectedSizeBytes = uint64(sizeBytes.Int64)
	}
	// No .dtsh PUT is minted here — see fillFileArtifactResolve: the durable index is published only via the
	// server-assigned staged TriggerDtshSync attempt, never a direct relay PUT.
}

var importHostBlocklist atomic.Pointer[func(host string) (entryID string, blocked bool)]

// SetImportHostBlocklist sets the in-memory blocklist that import sources and
// their redirects are checked against. Nil refuses no host.
func SetImportHostBlocklist(blocked func(host string) (entryID string, blocked bool)) {
	if blocked == nil {
		importHostBlocklist.Store(nil)
		return
	}
	importHostBlocklist.Store(&blocked)
}

// fillImportSourceResolve answers the upload relay for a VOD imported from a
// URL: the processing input is the tenant's source itself, which the relay
// fetches through its public-destination client. Nothing is presigned; the
// size is unknown here, so the relay probes it from the source. A blocked
// source answers SOURCE_MISSING with source_refused, which fails the import. A
// request that names a redirect host or address asks whether the import may read
// from it.
func fillImportSourceResolve(req *ipcpb.RelayResolveRequest, resp *ipcpb.RelayResolveResponse, nodeID string, row foghorndb.GetRelayVodMetadataRow, logger logging.Logger) {
	if !nodeMayServeTenant(nodeID, row.TenantID.String) {
		logger.WithFields(logging.Fields{"asset_hash": req.GetAssetHash(), "node_id": nodeID, "artifact_tenant": row.TenantID.String}).
			Warn("RelayResolve import denied: requesting node is not entitled to this artifact's tenant")
		return
	}
	hosts := []string{blocklist.URIHost(row.SourceUrl.String)}
	if redirectHost := req.GetRedirectHost(); redirectHost != "" {
		hosts = append(hosts, redirectHost)
	}
	if blocked := importHostBlocklist.Load(); blocked != nil {
		for _, host := range hosts {
			if entryID, refused := (*blocked)(host); refused {
				abuse.RecordBlocklistRefusal(row.TenantID.String)
				logger.WithFields(logging.Fields{
					"asset_hash": req.GetAssetHash(), "tenant_id": row.TenantID.String, "host": host, "blocklist_entry_id": entryID,
				}).Warn("RelayResolve import denied: the host is blocked")
				resp.SourceRefused = true
				return
			}
		}
	}
	resp.State = ipcpb.AssetState_ASSET_STATE_PLAYABLE
	if req.GetRedirectHost() != "" {
		return
	}
	resp.TenantSourceUrl = row.SourceUrl.String
	resp.PolicyHint = ipcpb.RelayResolveResponse_CACHE_HINT_PREFER_MEM
}

// fillPeerRelayFromLocalOrigin attempts to construct a peer-relay URL
// pointing at a local-cluster origin node that holds the canonical
// full file for the requested artifact. Returns true and populates
// resp.PeerRelayUrl + PeerRelayGrantId on success.
//
// The query gate is strict: role='origin', is_complete=true,
// is_orphaned=false, and recently-seen. is_complete is
// writer-authoritative — only finalizer RPCs flip it true, so the row
// reflects "this node's disk definitely holds the entire file" and
// not a sparse cache.
//
// Recursion invariant: this path returns a URL that the requester
// will hit directly; it never delegates to another peer relay. The
// requesting node is excluded: it is never handed a peer URL to itself.
func fillPeerRelayFromLocalOrigin(
	ctx context.Context,
	req *ipcpb.RelayResolveRequest,
	resp *ipcpb.RelayResolveResponse,
	requestingNodeID, tenantID string,
	sizeBytes sql.NullInt64,
	format sql.NullString,
	streamName sql.NullString,
	logger logging.Logger,
) bool {
	if db == nil {
		return false
	}
	if !relayExtMatchesFormat(req, format.String) {
		logRelayExtMismatch(logger, req, format.String)
		return false
	}
	var (
		originNodeID string
		baseURL      string
	)
	// COALESCE base_url from node_outputs because RegisterOriginArtifact
	// doesn't write per-row base_url (the StoredArtifact heartbeat
	// proto is per-artifact, not per-node). node_outputs is the
	// canonical per-node URL store updated by NodeLifecycle. Without
	// the JOIN, processed VOD output + DVR chapter VOD rows would
	// have empty base_url here and silently fall through to S3.
	//
	// last_seen_at > NOW() - 90s is the active-node freshness rule —
	// stricter than the 10min orphan threshold on purpose: peer-relay
	// has to dial the node immediately, so we want recent liveness,
	// not "hasn't been declared dead yet." A short heartbeat stall
	// produces a brief false negative; viewer falls back to S3 (synced)
	// or 503 (unsynced), and the next attempt recovers as soon as the
	// heartbeat resumes.
	row, found, err := FreshRelayOrigin(ctx, db, tenantID, req.GetAssetHash(), requestingNodeID)
	if err != nil {
		logger.WithError(err).WithField("asset_hash", req.GetAssetHash()).Warn("RelayResolve peer-relay lookup failed")
		return false
	}
	if !found {
		return false
	}
	originNodeID, baseURL = row.NodeID, strings.TrimSpace(row.BaseUrl)
	if baseURL == "" {
		return false
	}
	// Build path that mirrors the origin Helmsman's route layout:
	// flat for vod/upload, nested under stream for clip.
	ext := strings.TrimPrefix(req.GetExt(), ".")
	if ext == "" && format.Valid {
		ext = strings.TrimPrefix(format.String, ".")
	}
	if ext == "" {
		return false
	}
	var path string
	switch req.GetAssetKind() {
	case "clip":
		stream := strings.TrimSpace(streamName.String)
		if stream == "" {
			return false
		}
		// Encode the stream segment with the shared stream-name codec, as the
		// federation peer builder and the local STREAM_SOURCE builder do, so the
		// minted grant path and the path Helmsman actually receives are
		// byte-identical.
		path = "/internal/artifact/clip/" + mist.EncodeStreamNamePath(stream) + "/" + req.GetAssetHash() + "." + ext
	case "vod", "upload":
		path = "/internal/artifact/" + req.GetAssetKind() + "/" + req.GetAssetHash() + "." + ext
	default:
		return false
	}
	origin, originErr := PeerRelayOrigin(ctx, db, originNodeID, baseURL)
	if originErr != nil {
		logger.WithError(originErr).WithField("origin_node_id", originNodeID).Warn("RelayResolve peer-relay origin lookup failed")
		return false
	}
	if origin == "" {
		return false
	}
	decision, ok := DecideRelayFetch(ctx, tenantID, LocalRelaySource(originNodeID), requestingNodeID)
	if !ok {
		logRelayPeerWithheld(logger, req, requestingNodeID)
		return false
	}
	// One grant authorizes both the media URL and its .dtsh sidecar (Mist
	// derives the sidecar as media + ".dtsh"). The serving edge validates it
	// online via AuthorizeRelayPull — no signing key on the edge.
	dtshPath := path + ".dtsh"
	grantID, grantErr := MintRelayGrant(req.GetAssetHash(), originNodeID, []string{path, dtshPath})
	if grantErr != nil {
		logger.WithError(grantErr).Warn("RelayResolve mint peer-relay grant failed")
		return false
	}
	resp.State = ipcpb.AssetState_ASSET_STATE_PLAYABLE
	resp.PeerRelayUrl = origin + path
	resp.PeerRelayDtshUrl = origin + dtshPath
	resp.PeerRelayGrantId = grantID
	resp.PeerRelayPrivateAllowed = decision.PrivateAllowed
	// Refresh window stays under the grant TTL so a cached resolve re-resolves
	// (and re-mints) before the grant expires mid-fetch.
	resp.UrlTtlSeconds = peerRelayTTLSeconds(decision)
	if sizeBytes.Valid && sizeBytes.Int64 > 0 {
		resp.ExpectedSizeBytes = uint64(sizeBytes.Int64)
	}
	if format.Valid {
		resp.ContentType = contentTypeForFormat(format.String)
	}
	if streamName.Valid {
		resp.StreamInternalName = streamName.String
	}
	resp.PolicyHint = ipcpb.RelayResolveResponse_CACHE_HINT_PREFER_DISK
	return true
}

// PeerRelayOrigin returns the <scheme>://<host> a peer dials to reach
// nodeID's /internal/artifact/* relay, or "" when the node has no usable
// relay origin.
//
// Helmsman renders Caddy's @artifact_relay route only for the per-node edge
// FQDN its ConfigSeed carries as Site.EdgeDomain, and that FQDN has its own
// DNS record, so a node with a seeded edge domain is addressed at
// https://<edge domain>. The advertised base_url names the EDGE_PUBLIC_URL
// playback host, which Caddy routes to Mist. A node whose last seed carries no
// edge domain has no Caddy relay route; the only proxy that can carry one is
// the front of its advertised base, so the base's origin is used. That origin
// must be HTTPS: a peer sends the relay grant with every request, and the
// peer's HTTP client refuses plain HTTP, so a plain HTTP base is refused here
// with ErrPlainHTTPRelayOrigin.
func PeerRelayOrigin(ctx context.Context, conn foghorndb.DBTX, nodeID, baseURL string) (string, error) {
	origin, err := nodeRelayOrigin(ctx, conn, nodeID, baseURL)
	if err != nil || origin == "" {
		return "", err
	}
	if !isHTTPSOrigin(origin) {
		return "", ErrPlainHTTPRelayOrigin
	}
	return origin, nil
}

// nodeRelayOrigin is the origin a node's relay is reached at, whatever its
// scheme: the seeded edge domain, else the origin of its advertised base.
func nodeRelayOrigin(ctx context.Context, conn foghorndb.DBTX, nodeID, baseURL string) (string, error) {
	seed, err := readLastConfigSeed(ctx, conn, nodeID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if edgeDomain := strings.TrimSpace(seed.GetSite().GetEdgeDomain()); edgeDomain != "" {
		return "https://" + edgeDomain, nil
	}
	origin, _ := RelayPeerOrigin(baseURL)
	return origin, nil
}

func isHTTPSOrigin(origin string) bool {
	return strings.HasPrefix(strings.ToLower(origin), "https://")
}

// ErrPlainHTTPRelayOrigin marks a node whose only relay origin is plain HTTP.
var ErrPlainHTTPRelayOrigin = errors.New("node's relay origin is plain HTTP")

// peerRelayAddressesNode reports whether peerURL is served by nodeID's own
// relay, i.e. its origin is the one PeerRelayOrigin derives for that node.
func peerRelayAddressesNode(ctx context.Context, nodeID, peerURL string) bool {
	if db == nil || strings.TrimSpace(nodeID) == "" {
		return false
	}
	outputs, err := foghorndb.New(db).GetPersistedNodeOutputs(ctx, nodeID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false
	}
	own, err := nodeRelayOrigin(ctx, db, nodeID, outputs.BaseUrl)
	if err != nil || own == "" {
		return false
	}
	target, ok := RelayPeerOrigin(peerURL)
	return ok && strings.EqualFold(target, own)
}

// RelayPeerOrigin extracts <scheme>://<host> from a node's advertised
// base_url, dropping any path. node_outputs.base_url is the playback base
// (e.g. https://<edge>/view), so the playback path must not leak into the
// peer URL. Returns ok=false when base has no parseable scheme+host.
func RelayPeerOrigin(base string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", false
	}
	return u.Scheme + "://" + u.Host, true
}

func sendRelayResolveResponse(stream ipcpb.HelmsmanControl_ConnectServer, resp *ipcpb.RelayResolveResponse, logger logging.Logger) {
	msg := &ipcpb.ControlMessage{
		RequestId: resp.GetRequestId(),
		SentAt:    timestamppb.Now(),
		Payload:   &ipcpb.ControlMessage_RelayResolveResponse{RelayResolveResponse: resp},
	}
	if err := stream.Send(msg); err != nil {
		logger.WithError(err).WithField("asset_hash", resp.GetAssetHash()).Warn("Failed to send RelayResolveResponse")
	}
}

// generateDtshPresignedGETForKey mints a read URL for the EXACT recorded .dtsh object key (active_dtsh_key),
// the version-addressed index a completion published. Preferred over deriving from the media URL.
func generateDtshPresignedGETForKey(dtshKey string, expiry time.Duration) (string, error) {
	if s3Client == nil {
		return "", fmt.Errorf("s3 client not configured")
	}
	return s3Client.GeneratePresignedGET(dtshKey, expiry)
}

// generateDtshPresignedGET mirrors the PUT helper for sidecar reads (LEGACY: derives <media>.dtsh from the
// media URL, for rows synced before active_dtsh_key). Only called when foghorn.artifacts.dtsh_synced=true.
func generateDtshPresignedGET(mediaS3URL string, expiry time.Duration) (string, error) {
	if s3Client == nil {
		return "", fmt.Errorf("s3 client not configured")
	}
	key, err := keyFromMediaS3URL(mediaS3URL)
	if err != nil {
		return "", err
	}
	return s3Client.GeneratePresignedGET(key+".dtsh", expiry)
}

func keyFromMediaS3URL(mediaS3URL string) (string, error) {
	if strings.HasPrefix(mediaS3URL, "s3://") {
		return s3Client.ParseS3URL(mediaS3URL)
	}
	return mediaS3URL, nil
}

// fillCrossClusterArtifactFromCommodore is the processing-input (upload)
// cross-cluster fallback: a transcode whose source upload lives on a peer
// cluster. The processing input is an uploaded VOD, so it resolves BY HASH via
// ResolveVodHash (keyed on vod_hash) — not ResolveArtifactInternalName, which
// is keyed on internal_name and would never match a hash. Commodore returns
// the tenant's authorized cluster peers, so unlike vod/clip playback (which
// adopts at the front door) this path CAN enforce the federation allowlist
// here, on both the origin and any storage redirect. Returns silently (→ 404)
// when Commodore has no match or the origin is not an authorized peer.
func fillCrossClusterArtifactFromCommodore(ctx context.Context, req *ipcpb.RelayResolveRequest, resp *ipcpb.RelayResolveResponse, nodeID string, logger logging.Logger) {
	if CommodoreClient == nil {
		return
	}
	commodoreResp, err := CommodoreClient.ResolveVodHash(ctx, req.GetAssetHash())
	if err != nil || commodoreResp == nil || !commodoreResp.GetFound() {
		return
	}
	// TENANT BINDING: the local vod_metadata lookup missed, but this still resolves a URL for the artifact's
	// tenant — authorize the AUTHENTICATED requesting node against that tenant BEFORE federating, so a node
	// dedicated to another tenant cannot reach this tenant's federated processing input by knowing the hash.
	if !nodeMayServeTenant(nodeID, commodoreResp.GetTenantId()) {
		logger.WithFields(logging.Fields{"asset_hash": req.GetAssetHash(), "node_id": nodeID, "artifact_tenant": commodoreResp.GetTenantId()}).
			Warn("RelayResolve cross-cluster upload denied: requesting node is not entitled to this artifact's tenant")
		return
	}
	originCluster := commodoreResp.GetOriginClusterId()
	if originCluster == "" {
		return
	}
	peers := commodoreResp.GetClusterPeers()
	if !isAuthorizedPeerCluster(originCluster, peers) {
		logger.WithFields(logging.Fields{
			"asset_hash":     req.GetAssetHash(),
			"origin_cluster": originCluster,
		}).Warn("RelayResolve: cross-cluster processing input origin is not an authorized peer")
		return
	}
	authorizeRedirect := func(c string) bool { return isAuthorizedPeerCluster(c, peers) }
	fillCrossClusterArtifact(ctx, req, resp, logger, nodeID, originCluster, commodoreResp.GetTenantId(), "vod", authorizeRedirect)
}

// fillCrossClusterArtifact federates to a known peer cluster for a
// presigned read URL. Used both when an adopted row points at a peer
// (storage_cluster_id set, no local s3_url) and when no local row
// exists at all (direct-dial via fillCrossClusterArtifactFromCommodore).
// authorizeRedirect gates the storage-redirect target against the tenant peer
// allowlist; pass nil only for an already-adopted row (its origin/storage were
// allowlist-checked at adopt time and RelayResolve has no tenant peer set).
//
// requestingNodeID is never handed a peer-relay URL that addresses its own
// relay: when one Foghorn pool serves both the node's cluster and the
// artifact's recorded cluster, the origin answer for a hot, unsynced artifact
// names the origin node, which may be the requester itself. That node holds the
// canonical file, so it gets no peer source and Mist reads (or builds) the
// index locally instead of the relay fetching its own sidecar from itself.
func fillCrossClusterArtifact(ctx context.Context, req *ipcpb.RelayResolveRequest, resp *ipcpb.RelayResolveResponse, logger logging.Logger, requestingNodeID, peerClusterID, tenantID, artifactType string, authorizeRedirect func(string) bool) {
	result, err := ResolveCrossClusterArtifactURL(ctx, req.GetAssetHash(), artifactType, tenantID, peerClusterID, authorizeRedirect)
	if err != nil || result == nil {
		// The relay answers 404 to its caller; the federation cause (deps
		// unwired, peer unreachable, origin refusal) is only visible here.
		if logger != nil {
			logger.WithError(err).WithFields(logging.Fields{
				"asset_hash": req.GetAssetHash(), "artifact_type": artifactType, "tenant_id": tenantID, "origin_cluster": peerClusterID,
			}).Warn("RelayResolve: cross-cluster artifact not retrievable from origin")
		}
		return
	}
	if !relayExtMatchesFormat(req, result.Format) {
		logRelayExtMismatch(logger, req, result.Format)
		return
	}
	if result.PeerRelayURL != "" && peerRelayAddressesNode(ctx, requestingNodeID, result.PeerRelayURL) {
		if logger != nil {
			logger.WithFields(logging.Fields{
				"asset_hash": req.GetAssetHash(), "node_id": requestingNodeID, "origin_cluster": peerClusterID,
			}).Debug("RelayResolve: origin cluster named the requesting node as the peer-relay origin; no peer source")
		}
		return
	}
	if result.PeerRelayURL != "" && (!isHTTPSOrigin(result.PeerRelayURL) || (result.PeerRelayDtshURL != "" && !isHTTPSOrigin(result.PeerRelayDtshURL))) {
		if logger != nil {
			logger.WithFields(logging.Fields{
				"asset_hash": req.GetAssetHash(), "node_id": requestingNodeID, "origin_cluster": peerClusterID,
			}).Warn("RelayResolve: refused the origin cluster's plain HTTP peer-relay URL; no peer source")
		}
		return
	}
	var decision RelayDecision
	if result.PeerRelayURL != "" {
		// The peer's cell names its node's cluster. The tenant's signed authority
		// says which cell each cluster belongs to, so that cell can only name its own.
		source := RelaySource{ClusterID: result.PeerRelayClusterID, PeerClusterID: result.OriginClusterID}
		if result.StorageClusterID != "" {
			source.PeerClusterID = result.StorageClusterID
		}
		var ok bool
		if decision, ok = DecideRelayFetch(ctx, tenantID, source, requestingNodeID); !ok {
			logRelayPeerWithheld(logger, req, requestingNodeID)
			return
		}
	}
	resp.State = ipcpb.AssetState_ASSET_STATE_PLAYABLE
	// Origin may have returned an S3 presigned URL (synced case) OR a
	// peer-relay URL + grant (hot-but-unsynced case). Forward whichever the
	// requesting Helmsman should hit; the grant_id is opaque here and is
	// validated only by the origin cluster's Foghorn at pull time.
	if result.PeerRelayURL != "" {
		resp.PeerRelayUrl = result.PeerRelayURL
		resp.PeerRelayDtshUrl = result.PeerRelayDtshURL
		resp.PeerRelayGrantId = result.PeerRelayGrantID
		// A peer-relay grant dies at relayGrantTTL; the requesting relay
		// caches this resolve and replays the same grant id, so the cache
		// MUST expire (at 0.8×TTL, resolver.go) before the grant does or
		// the origin starts 401ing mid-session with no self-heal. Bound it
		// under the grant TTL, exactly as the local-origin path does.
		resp.PeerRelayPrivateAllowed = decision.PrivateAllowed
		resp.UrlTtlSeconds = peerRelayTTLSeconds(decision)
	} else {
		resp.MediaPresignedUrl = result.URL
		resp.DtshPresignedGet = result.DtshURL
		// The origin cell chose these URLs' lifetime and signed it into them.
		// Helmsman replays a cached resolve until its TTL lapses and the store
		// refuses an expired URL, so the TTL ends before the earliest signed
		// expiry; the next resolve asks the origin for fresh URLs.
		resp.UrlTtlSeconds = int64(presignedResolveTTL(time.Now(), relayURLTTL, result.URL, result.DtshURL).Seconds())
	}
	if artifactType == "vod" || artifactType == "clip" {
		// vod/clip implies a single media file — no special hint.
		resp.PolicyHint = ipcpb.RelayResolveResponse_CACHE_HINT_PREFER_DISK
	}
	if result.Format != "" {
		resp.ContentType = contentTypeForFormat(result.Format)
	}
	if result.SizeBytes > 0 {
		// Block cache needs total size up-front to plan range splits;
		// without it, the relay degrades to no-cache pass-through.
		resp.ExpectedSizeBytes = result.SizeBytes
		// The origin cluster read the size from its own row, so it is the
		// current version after a replace there: the requesting node's relay
		// serves no whole copy or block cache of another size.
		if artifactType == "vod" {
			resp.CurrentSizeBytes = result.SizeBytes
			resp.CurrentObjectVersion = result.ObjectVersion
		}
	}
	logger.WithFields(logging.Fields{
		"asset_hash":         req.GetAssetHash(),
		"peer_cluster":       peerClusterID,
		"storage_cluster_id": result.StorageClusterID,
		"peer_relay":         result.PeerRelayURL != "",
	}).Debug("RelayResolve: federated URL from peer cluster")
}

func logRelayPeerWithheld(logger logging.Logger, req *ipcpb.RelayResolveRequest, nodeID string) {
	if logger != nil {
		logger.WithFields(logging.Fields{"asset_hash": req.GetAssetHash(), "node_id": nodeID}).
			Warn("RelayResolve: no peer source, because this node's Helmsman cannot check its address")
	}
}

// relayExtMatchesFormat reports whether the container a vod/clip relay request
// names is the artifact's current format. STREAM_SOURCE builds the relay path
// from that format, so a different extension is a path built before the
// artifact moved to another container (an upload replaced by its processed
// output); its bytes are no longer the artifact, and the resolve answers
// SOURCE_MISSING instead of handing out the other container under the old
// name. Upload reads name the uploaded source's own extension and are not
// compared. An empty extension or format has nothing to compare.
func relayExtMatchesFormat(req *ipcpb.RelayResolveRequest, format string) bool {
	if req.GetAssetKind() != "vod" && req.GetAssetKind() != "clip" {
		return true
	}
	ext := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(req.GetExt()), "."))
	format = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), "."))
	return ext == "" || format == "" || ext == format
}

func logRelayExtMismatch(logger logging.Logger, req *ipcpb.RelayResolveRequest, format string) {
	if logger == nil {
		return
	}
	logger.WithFields(logging.Fields{
		"asset_hash": req.GetAssetHash(),
		"asset_kind": req.GetAssetKind(),
		"ext":        req.GetExt(),
		"format":     format,
	}).Info("RelayResolve: requested container is not the artifact's current format; source missing")
}

// contentTypeForFormat is a tiny map from artifact format strings to MIME
// types so the relay can echo a usable Content-Type on first response.
func contentTypeForFormat(format string) string {
	switch strings.ToLower(strings.TrimPrefix(format, ".")) {
	case "mp4", "mov", "m4v":
		return "video/mp4"
	case "mkv":
		return "video/x-matroska"
	case "webm":
		return "video/webm"
	case "ts", "m2ts", "mts":
		return "video/mp2t"
	case "m3u8", "m3u":
		return "application/vnd.apple.mpegurl"
	default:
		return ""
	}
}
