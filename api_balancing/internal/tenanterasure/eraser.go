// Package tenanterasure deletes what one media cell holds of a closed account:
// its media, the copies on edge nodes, its rows and its Redis keys.
package tenanterasure

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/jobs"
	"frameworks/api_balancing/internal/storage"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/artifactid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

const (
	// deleteTime bounds the deletions one pass starts. The caller repeats the
	// pass until nothing remains.
	deleteTime     = 30 * time.Second
	deletePage     = 100
	copiesPage     = 1000
	purgePerPass   = 500
	sweepsPerPass  = 500
	sendsPerPass   = 2000
	namedPerReport = 5
	// clockDifference is how far the clocks of two hosts are taken to differ.
	clockDifference = 5 * time.Minute
)

// ErrTenantOpen refuses the erasure of an account this cell knows as open. The
// signed authority says the same of a closed and a suspended account; Commodore,
// which knows the difference, asks for the erasure of closed ones only.
var ErrTenantOpen = errors.New("the account is not closed in this cell")

// Deleter is the deletion path of one artifact, as a tenant's own delete uses
// it.
type Deleter interface {
	// DeleteArtifact deletes one clip, recording or video.
	DeleteArtifact(ctx context.Context, tenantID, requestedBy, artifactType, hash string) error
	// StopStreams ends the tenant's live streams.
	StopStreams(ctx context.Context, tenantID string) error
}

// ObjectStore is the cell's own object storage.
type ObjectStore interface {
	DeletePrefix(ctx context.Context, prefix string) (int, error)
	ListPrefix(ctx context.Context, prefix string) ([]string, error)
	// DeleteVersions deletes the versions that deleted and overwritten objects
	// left behind. storage.ErrVersionsNotListed says that the store does not show
	// whether it has any.
	DeleteVersions(ctx context.Context, prefix string) (int, error)
	// VisitVersions calls visit with the key of every version under prefix, also
	// of deleted objects. storage.ErrVersionsNotListed is as for DeleteVersions.
	VisitVersions(ctx context.Context, prefix string, visit func(key string)) error
	// KeepsVersions reports whether the bucket keeps, or once kept, old versions.
	KeepsVersions(ctx context.Context) (bool, error)
	Bucket() string
	ListMultipartUploads(ctx context.Context, prefix string) ([]storage.OpenUpload, error)
	AbortMultipartUpload(ctx context.Context, key, uploadID string) error
}

// KeyStore is the cell's Redis state.
type KeyStore interface {
	EraseTenantKeys(ctx context.Context, cells []string, tenantID string, names map[string]struct{}, now time.Time) (map[string]int64, error)
}

// Eraser erases accounts from one cell.
type Eraser struct {
	DB     *sql.DB
	Logger logging.Logger
	// Confirm asks Commodore whether the request to erase the account is open.
	// The cell's own copy of the account's state can be missing or old.
	Confirm erasureserver.Confirm
	Deleter Deleter
	Cleaner *artifacts.Cleaner
	// Objects is nil in a cell without storage of its own.
	Objects ObjectStore
	// Keys is nil in a cell without Redis.
	Keys KeyStore
	// Cells are the cell IDs that start the cell's Redis keys.
	Cells []string
	// Nodes returns the cluster of every edge node of the cell, connected or not.
	Nodes func() (map[string]string, error)
	// Terminal returns which of the nodes were evicted or retired and since when,
	// and which no cell ever reported. A node that left can never connect again.
	Terminal func(ctx context.Context, nodeIDs []string) (*quartermasterpb.ListTerminalNodesResponse, error)
	// MayHold reports whether a node of the cluster can have the tenant's media.
	MayHold func(ctx context.Context, clusterID, tenantID string) (bool, error)
	// Send tells a node to delete an artifact.
	Send func(nodeID, artifactType, hash string) error
}

// Remaining is one thing the cell still holds of the account.
type Remaining struct {
	// Kind says what it is, for example edge_copy.
	Kind string
	// Name is the node, prefix or table it is on.
	Name  string
	Count int64
	// Detail says why it is still there.
	Detail string
}

// Result is what one pass leaves.
type Result struct {
	// Remaining is empty when a recount found nothing.
	Remaining []Remaining
	// Unconfirmed is what an earlier or this pass wrote off, because nobody can
	// confirm any more that it is deleted.
	Unconfirmed []Remaining
}

type pass struct {
	*Eraser
	tenant, requestedBy string
	streamsPending      bool
	queries             *foghorndb.Queries
	remaining           []Remaining
}

func (p *pass) remains(kind, name string, count int64, detail string) {
	p.remaining = append(p.remaining, Remaining{Kind: kind, Name: name, Count: count, Detail: detail})
}

func (p *pass) failed(kind, name string, err error) {
	p.Logger.WithError(err).WithFields(logging.Fields{"tenant_id": p.tenant, "step": kind, "name": name}).Warn("Tenant erasure step failed; the next pass repeats it")
	p.remains(kind, name, 1, err.Error())
}

func (p *pass) unconfirmed(ctx context.Context, kind, name string, copies int64, detail string) error {
	return p.queries.RecordTenantErasureUnconfirmed(ctx, foghorndb.RecordTenantErasureUnconfirmedParams{TenantID: p.tenant, Kind: kind, Name: name, Copies: copies, Detail: detail})
}

// Run does one pass over the tenant and returns what the cell still holds. A pass is bounded and safe to
// repeat, also at the same time on another replica. An error means the pass did
// not start.
//
// streamsPending says that the catalog still deletes streams of the account. It
// needs the cell's answers for them, so the rows and keys stay until then.
func (e *Eraser) Run(ctx context.Context, tenantID, requestedBy string, streamsPending bool) (Result, error) {
	p := &pass{Eraser: e, tenant: tenantID, requestedBy: requestedBy, streamsPending: streamsPending, queries: foghorndb.New(e.DB)}
	authority, err := p.queries.GetTenantAuthorityForErasure(ctx, tenantID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return Result{}, fmt.Errorf("read the account's state in this cell: %w", err)
	case !authority.Expired && authority.Lifecycle == "active":
		return Result{}, ErrTenantOpen
	}
	if err := p.queries.StartTenantErasure(ctx, tenantID); err != nil {
		return Result{}, fmt.Errorf("record the erasure: %w", err)
	}
	if _, err := p.queries.RecordTenantErasureAssets(ctx, tenantID); err != nil {
		return Result{}, fmt.Errorf("record the account's asset keys: %w", err)
	}
	p.run(ctx)
	unconfirmed, err := p.queries.ListTenantErasureUnconfirmed(ctx, tenantID)
	if err != nil {
		return Result{}, fmt.Errorf("list what could not be confirmed: %w", err)
	}
	result := Result{Remaining: p.remaining}
	for _, item := range unconfirmed {
		result.Unconfirmed = append(result.Unconfirmed, Remaining{Kind: item.Kind, Name: item.Name, Count: item.Copies, Detail: item.Detail})
	}
	return result, nil
}

func (p *pass) run(ctx context.Context) {
	if err := p.Deleter.StopStreams(ctx, p.tenant); err != nil {
		p.failed("live_stream", "", err)
	}
	p.deleteMedia(ctx)
	settled, err := p.queries.SettleTenantErasureMedia(ctx, foghorndb.SettleTenantErasureMediaParams{TenantID: p.tenant, UploadWindow: storage.LongestUploadURL.String()})
	if err != nil {
		p.failed("artifact", "", err)
		return
	}
	if settled.MediaDeletedAt.Valid {
		if gone, copiesErr := p.dropCopies(ctx); copiesErr != nil {
			p.failed("edge_copy", "", copiesErr)
		} else if len(gone) > 0 {
			if _, purgeErr := jobs.PurgeErasedTenantArtifacts(ctx, p.DB, p.Cleaner, p.Logger, p.tenant, gone); purgeErr != nil {
				p.failed("artifact_purge", "", purgeErr)
			}
		}
	}
	counts, err := p.queries.CountTenantErasureArtifacts(ctx, p.tenant)
	if err != nil {
		p.failed("artifact", "", err)
		return
	}
	if counts.Undeleted > 0 {
		p.remains("artifact", "", counts.Undeleted, "not deleted yet")
	}
	if counts.Unacknowledged > 0 {
		p.remains("catalog", "", counts.Unacknowledged, "the catalog has not acknowledged the deletion")
	}
	if rest := counts.Total - counts.Undeleted - counts.Unacknowledged; rest > 0 {
		p.remains("artifact_purge", "", rest, "deleted artifacts that still have a row")
	}
	if counts.ThumbnailSweeps > 0 {
		p.remains("thumbnail", "", counts.ThumbnailSweeps, "thumbnail directories that are swept a second time")
	}
	if counts.Total > 0 || counts.ThumbnailSweeps > 0 {
		return
	}
	if !settled.UploadsExpired {
		p.remains("upload", "", 1, fmt.Sprintf("uploads that were allowed before the deletion can arrive until %s", settled.MediaDeletedAt.Time.Add(storage.LongestUploadURL).UTC().Format(time.RFC3339)))
		return
	}
	p.sweepObjects(ctx)
	if p.streamsPending {
		p.remains("stream", "", 1, "the catalog has not finished deleting the account's streams")
	}
	if len(p.remaining) > 0 {
		return
	}
	p.deleteRowsAndKeys(ctx)
}

// deleteMedia deletes what is not deleted yet through the calls a tenant's own
// delete uses. A hold or a missing expiry keeps nothing here.
func (p *pass) deleteMedia(ctx context.Context) {
	if _, err := p.queries.CancelTenantProcessingJobs(ctx, p.tenant); err != nil {
		p.failed("processing_job", "", err)
	}
	streams, err := p.queries.ListTenantStreamsWithThumbnails(ctx, foghorndb.ListTenantStreamsWithThumbnailsParams{TenantID: p.tenant, PageSize: sweepsPerPass})
	if err != nil {
		p.failed("thumbnail", "", err)
	}
	for _, stream := range streams {
		if err := control.RecordStreamCleanupObligation(ctx, p.DB, p.tenant, stream); err != nil {
			p.failed("thumbnail", stream, err)
		}
	}
	until := time.Now().Add(deleteTime)
	failures := 0
	for time.Now().Before(until) && ctx.Err() == nil {
		page, err := p.queries.ListTenantArtifactsToErase(ctx, foghorndb.ListTenantArtifactsToEraseParams{TenantID: p.tenant, PageSize: deletePage})
		if err != nil {
			p.failed("artifact", "", err)
			return
		}
		failedInPage := 0
		for _, artifact := range page {
			if ctx.Err() != nil {
				return
			}
			if artifact.FederatedPointer || artifact.OriginType == "dvr_chapter" || artifact.ArtifactType == "chapter" {
				_, err = p.queries.DeleteTenantArtifactForErasure(ctx, foghorndb.DeleteTenantArtifactForErasureParams{ArtifactHash: artifact.ArtifactHash, TenantID: p.tenant})
			} else {
				err = p.Deleter.DeleteArtifact(ctx, p.tenant, p.requestedBy, artifact.ArtifactType, artifact.ArtifactHash)
			}
			if err != nil {
				failedInPage++
				if failures++; failures <= namedPerReport {
					p.failed("artifact", artifact.ArtifactHash, err)
				}
			}
		}
		control.NotifyCatalogDirty()
		// The rows that failed fill the next page again.
		if len(page) < deletePage || failedInPage > 0 {
			return
		}
	}
}

// dropCopies tells every node that can have a copy of a deleted artifact to
// delete it, reports the nodes that have not confirmed, and returns the
// artifacts no node has. A node that was evicted or retired can never confirm,
// so its copies are written off by name. A node without a copy on record is not
// asked when it cannot have one: it never connected, or it left before the
// artifact existed.
func (p *pass) dropCopies(ctx context.Context) (gone []string, err error) {
	nodes, err := p.Nodes()
	if err != nil {
		return nil, fmt.Errorf("list the cell's edge nodes: %w", err)
	}
	var candidates []string
	unknown := map[string]string{}
	for node, cluster := range nodes {
		may, holdErr := p.MayHold(ctx, cluster, p.tenant)
		if holdErr != nil {
			unknown[node] = holdErr.Error()
		}
		if may || holdErr != nil {
			candidates = append(candidates, node)
		}
	}
	holders, err := p.queries.ListTenantErasureHolders(ctx, p.tenant)
	if err != nil {
		return nil, err
	}
	asked := append(slices.Clone(candidates), holders...)
	slices.Sort(asked)
	asked = slices.Compact(asked)
	var platform *quartermasterpb.ListTerminalNodesResponse
	undecided := ""
	if len(asked) > 0 {
		if platform, err = p.Terminal(ctx, asked); err != nil {
			platform, undecided = nil, "; whether it left the platform is unknown: "+err.Error()
		}
	}
	left := platform.GetNodeIds()
	never, err := p.neverConnected(ctx, candidates, holders, platform.GetUnreportedNodeIds())
	if err != nil {
		return nil, err
	}
	owed, writtenOff := map[string]int64{}, map[string]int64{}
	sends := 0
	for after := ""; ; {
		page, err := p.queries.ListTenantErasureCopies(ctx, foghorndb.ListTenantErasureCopiesParams{TenantID: p.tenant, AfterHash: after, PageSize: copiesPage})
		if err != nil {
			return nil, err
		}
		for _, artifact := range page {
			after = artifact.ArtifactHash
			owing := slices.Clone(artifact.Holders)
			madeAt, known := artifactMadeAt(artifact)
			for _, node := range candidates {
				if slices.Contains(artifact.Confirmed, node) || slices.Contains(owing, node) || never.includes(node, madeAt, known) {
					continue
				}
				leftAt := platform.GetTerminalAt()[node]
				if known && leftAt != nil && slices.Contains(left, node) &&
					madeAt.After(leftAt.AsTime().Add(control.TerminalNodeEndsWithin+clockDifference)) {
					continue
				}
				owing = append(owing, node)
			}
			owing = slices.DeleteFunc(owing, func(node string) bool {
				if !slices.Contains(left, node) {
					return false
				}
				writtenOff[node]++
				return true
			})
			for _, node := range owing {
				owed[node]++
				if _, unreachable := unknown[node]; unreachable || sends >= sendsPerPass {
					continue
				}
				sends++
				if sendErr := p.Send(node, artifact.ArtifactType, artifact.ArtifactHash); sendErr != nil {
					unknown[node] = sendErr.Error()
				}
			}
			if len(owing) == 0 && len(gone) < purgePerPass {
				gone = append(gone, artifact.ArtifactHash)
			}
		}
		if len(page) < copiesPage {
			break
		}
	}
	for _, node := range slices.Sorted(maps.Keys(owed)) {
		detail := "told to delete its copies; not confirmed yet"
		if reason := unknown[node]; reason != "" {
			detail = "not reached: " + reason
		}
		p.remains("edge_copy", node, owed[node], detail+undecided)
	}
	// The record comes first: without the copies nothing names the node.
	for node, copies := range writtenOff {
		if err := p.unconfirmed(ctx, "edge_copy", node, copies, "the node was evicted or retired; the deletion of its local files is not confirmed"); err != nil {
			return nil, err
		}
	}
	if len(left) > 0 {
		if _, err := p.queries.ForgetTenantErasureCopies(ctx, foghorndb.ForgetTenantErasureCopiesParams{TenantID: p.tenant, NodeIds: left}); err != nil {
			return nil, err
		}
	}
	return gone, nil
}

// neverConnected are nodes that this cell has no connection of on record, and
// from when the record is complete.
type neverConnected struct {
	nodes []string
	// always means that the record misses no connection at all.
	always bool
	since  foghorndb.GetNodeConnectionRecordStartRow
}

// includes reports whether the node cannot have a copy of an artifact made at
// madeAt. An older artifact can have reached it before the record was complete.
func (n neverConnected) includes(node string, madeAt time.Time, known bool) bool {
	return slices.Contains(n.nodes, node) &&
		(n.always || known && n.since.Known && madeAt.After(n.since.CompleteSince.Add(clockDifference)))
}

// neverConnected returns the candidates that never connected to this cell nor,
// as Quartermaster says, to another one. A node with a copy on record did.
func (p *pass) neverConnected(ctx context.Context, candidates, holders, unreported []string) (neverConnected, error) {
	var none neverConnected
	connected, err := p.queries.ListConnectedBefore(ctx, candidates)
	if err != nil {
		return none, fmt.Errorf("list the nodes that connected before: %w", err)
	}
	since, err := p.queries.GetNodeConnectionRecordStart(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return none, fmt.Errorf("read since when connections are on record: %w", err)
	}
	never := neverConnected{always: err != nil, since: since}
	for _, node := range candidates {
		if slices.Contains(unreported, node) && !slices.Contains(connected, node) && !slices.Contains(holders, node) {
			never.nodes = append(never.nodes, node)
		}
	}
	return never, nil
}

// artifactMadeAt returns a time before which no file of the artifact existed.
// The row can be younger than the media, so the time comes from the hash; that
// of a chapter has none, and its recording's counts. It reports false when
// neither says.
func artifactMadeAt(artifact foghorndb.ListTenantErasureCopiesRow) (time.Time, bool) {
	hash := artifact.ArtifactHash
	if artifact.RecordingHash != "" {
		hash = artifact.RecordingHash
	}
	at, ok := artifactid.MadeAt(hash)
	if ok && artifact.CreatedAt.Before(at) {
		at = artifact.CreatedAt
	}
	return at, ok
}

// sweepObjects empties every prefix that belongs to the tenant or to one of its
// assets, old versions included, and lists it again.
func (p *pass) sweepObjects(ctx context.Context) {
	if p.Objects != nil {
		for _, kind := range []string{"clips", "dvr", "vod"} {
			prefix := kind + "/" + p.tenant + "/"
			// The names are recorded first: the sweep removes what carries them.
			err := p.recordStoredAssets(ctx, kind, prefix)
			if err == nil {
				err = p.sweepPrefix(ctx, prefix)
			}
			if err != nil {
				p.failed("object", prefix, err)
			}
		}
	}
	if err := p.nameUnnamedThumbnails(ctx); err != nil {
		p.failed("object", "thumbnails", err)
	}
	assets, err := p.queries.ListUnsweptTenantErasureAssets(ctx, foghorndb.ListUnsweptTenantErasureAssetsParams{TenantID: p.tenant, PageSize: sweepsPerPass})
	if err != nil {
		p.failed("object", "thumbnails", err)
		return
	}
	failures := 0
	for _, asset := range assets {
		prefix := artifacts.BuildThumbnailPrefix(asset)
		err := ctx.Err()
		if err == nil && p.Objects != nil {
			err = p.sweepPrefix(ctx, prefix)
		}
		if err == nil {
			control.PushChandlerThumbnailInvalidate(asset, p.Logger)
			err = p.queries.DeleteErasedAssetCleanupRows(ctx, asset)
		}
		if err == nil {
			err = p.queries.MarkTenantErasureAssetSwept(ctx, foghorndb.MarkTenantErasureAssetSweptParams{TenantID: p.tenant, AssetKey: asset})
		}
		if err != nil {
			if failures++; failures <= namedPerReport {
				p.failed("object", prefix, err)
			}
		}
	}
	if left, err := p.queries.CountUnsweptTenantErasureAssets(ctx, p.tenant); err != nil {
		p.failed("object", "thumbnails", err)
	} else if left > 0 {
		p.remains("object", "thumbnails", left, "thumbnail directories that are not swept yet")
	}
}

// recordStoredAssets records the assets that keys under the tenant's own prefix
// name, old versions included. Their rows can be gone since long before the
// erasure, while a thumbnail's key names only the asset.
func (p *pass) recordStoredAssets(ctx context.Context, kind, prefix string) error {
	assets := map[string]struct{}{}
	visit := func(key string) {
		if asset := assetOfKey(kind, strings.TrimPrefix(key, prefix)); asset != "" {
			assets[asset] = struct{}{}
		}
	}
	current, err := p.Objects.ListPrefix(ctx, prefix)
	if err != nil {
		return err
	}
	for _, key := range current {
		visit(key)
	}
	if err = p.Objects.VisitVersions(ctx, prefix, visit); err != nil && !errors.Is(err, storage.ErrVersionsNotListed) {
		return err
	}
	if len(assets) == 0 {
		return nil
	}
	_, err = p.queries.RecordTenantErasureStoredAssets(ctx, foghorndb.RecordTenantErasureStoredAssetsParams{
		TenantID: p.tenant, ArtifactType: strings.TrimSuffix(kind, "s"), AssetKeys: slices.Sorted(maps.Keys(assets)),
	})
	return err
}

// assetOfKey reads the asset from a key without its tenant prefix:
// clips {stream}/{asset}.{format}, dvr {stream}/{asset}/…, vod {asset}/….
func assetOfKey(kind, rest string) string {
	parts := strings.Split(rest, "/")
	switch {
	case kind == "clips" && len(parts) == 2:
		asset, _, _ := strings.Cut(parts[1], ".")
		return asset
	case kind == "dvr" && len(parts) > 2:
		return parts[1]
	case kind == "vod" && len(parts) > 1:
		return parts[0]
	}
	return ""
}

// nameUnnamedThumbnails reports what no row and no key can lead to: thumbnail
// versions of a stream or asset that was deleted before the erasure and left
// nothing under the tenant's prefixes.
func (p *pass) nameUnnamedThumbnails(ctx context.Context) error {
	if p.Objects == nil {
		return nil
	}
	keeps, err := p.Objects.KeepsVersions(ctx)
	if err != nil && !errors.Is(err, storage.ErrVersionsNotListed) {
		return err
	}
	if err == nil && !keeps {
		return nil
	}
	return p.unconfirmed(ctx, "thumbnail_versions", p.Objects.Bucket(), 1,
		"the bucket can keep old versions; thumbnails of streams and assets that were deleted before the erasure carry no account name")
}

func (p *pass) sweepPrefix(ctx context.Context, prefix string) error {
	uploads, err := p.Objects.ListMultipartUploads(ctx, prefix)
	if err != nil {
		return err
	}
	for _, upload := range uploads {
		if abortErr := p.Objects.AbortMultipartUpload(ctx, upload.Key, upload.UploadID); abortErr != nil && !strings.Contains(abortErr.Error(), "NoSuchUpload") {
			return abortErr
		}
	}
	if _, err = p.Objects.DeletePrefix(ctx, prefix); err != nil {
		return err
	}
	_, err = p.Objects.DeleteVersions(ctx, prefix)
	if errors.Is(err, storage.ErrVersionsNotListed) {
		err = p.unconfirmed(ctx, "object_versions", p.Objects.Bucket(), 1, err.Error()+"; old versions of the account's objects may remain in the bucket")
	}
	if err != nil {
		return err
	}
	left, err := p.Objects.ListPrefix(ctx, prefix)
	if err != nil {
		return err
	}
	if uploads, err = p.Objects.ListMultipartUploads(ctx, prefix); err != nil {
		return err
	}
	if len(left)+len(uploads) > 0 {
		return fmt.Errorf("%d objects and %d open uploads are listed after the deletion", len(left), len(uploads))
	}
	return nil
}

// deleteRowsAndKeys removes the tenant's other rows and its Redis keys. The keys
// go first, because the rows hold the stream names that find them.
func (p *pass) deleteRowsAndKeys(ctx context.Context) {
	if p.Keys != nil {
		names, err := p.names(ctx)
		if err != nil {
			p.failed("redis", "", err)
			return
		}
		left, err := p.Keys.EraseTenantKeys(ctx, p.Cells, p.tenant, names, time.Now())
		if err != nil {
			p.failed("redis", "", err)
			return
		}
		for _, kind := range slices.Sorted(maps.Keys(left)) {
			p.remains("redis", kind, left[kind], "still names the account")
		}
		if len(left) > 0 {
			return
		}
	}
	closed, err := p.queries.CloseTenantErasure(ctx, p.tenant)
	if err != nil {
		p.failed("row", "", err)
		return
	}
	if closed == 0 {
		p.remains("artifact", "", 1, "media appeared during the pass")
		return
	}
	registry, err := erasure.Load("foghorn")
	if err != nil {
		p.failed("row", "", err)
		return
	}
	result, err := erasure.Erase(ctx, p.DB, registry, erasure.Request{TenantID: p.tenant})
	if err != nil {
		p.failed("row", "", err)
		return
	}
	if !result.Counted {
		p.remains("row", "", 1, "the deletion of the account's rows continues")
	}
	for _, count := range result.Counts {
		if count.Remaining() > 0 {
			p.remains("row", count.Table, count.Remaining(), "rows of the account")
		}
	}
}

func (p *pass) names(ctx context.Context) (map[string]struct{}, error) {
	listed, err := p.queries.ListTenantErasureNames(ctx, p.tenant)
	if err != nil {
		return nil, err
	}
	assets, err := p.queries.ListTenantErasureAssetKeys(ctx, p.tenant)
	if err != nil {
		return nil, err
	}
	names := map[string]struct{}{p.tenant: {}}
	for _, name := range append(listed, assets...) {
		// A runtime name is a wildcard stream and the name itself: live+name.
		names[name[strings.LastIndex(name, "+")+1:]] = struct{}{}
	}
	delete(names, "")
	return names, nil
}
