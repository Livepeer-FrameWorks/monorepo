package grpc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	foghornclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	fwdb "github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// mediaErasureTime bounds one pass over every cell.
	mediaErasureTime = 2 * time.Minute
	// mediaErasureStreams bounds the stream deletions one pass starts.
	mediaErasureStreams = 500
)

// TenantMediaEraser erases all media of a closed account. The step is complete
// when a pass leaves nothing remaining and returns no error. It needs the account's stream and
// asset rows in Commodore, so it completes before those are erased.
type TenantMediaEraser interface {
	EraseTenantMedia(ctx context.Context, tenantID, operatorID string) (MediaErasure, error)
}

// MediaErasure is what one pass leaves.
type MediaErasure struct {
	Remaining []MediaRemaining
	// Unconfirmed is what was written off, because nobody can confirm any more
	// that it is deleted. It does not keep the step open.
	Unconfirmed []MediaRemaining
}

// MediaRemaining is one thing that is still there after a pass.
type MediaRemaining struct {
	// Cell is empty for what Commodore itself holds.
	Cell string
	// Kind is a kind of foghorn.TenantMediaRemaining, or cell for a cell that did
	// not answer.
	Kind   string
	Name   string
	Count  int64
	Detail string
}

var _ TenantMediaEraser = (*CommodoreServer)(nil)

// EraseTenantMedia does one bounded pass that deletes the account's streams and
// has every cell that can hold its media erase the account. It is safe to
// repeat. An error means the pass did not reach the cells.
func (s *CommodoreServer) EraseTenantMedia(ctx context.Context, tenantID, operatorID string) (MediaErasure, error) {
	blockers, err := s.erasureBlockers(ctx, tenantID)
	if err != nil {
		return MediaErasure{}, err
	}
	if len(blockers) > 0 {
		return MediaErasure{}, status.Errorf(codes.FailedPrecondition, "the media of this account cannot be erased: %s", blockers[0].GetDetail())
	}
	ctx, cancel := context.WithTimeout(ctx, mediaErasureTime)
	defer cancel()
	queries := commodoredb.New(s.dbFor(ctx))
	// The request holds the cells. Without one the erasure would start by
	// deleting the rows that name them.
	request, err := queries.GetAccountErasure(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return MediaErasure{}, status.Error(codes.FailedPrecondition, "no erasure of this account was requested")
	}
	if err != nil {
		return MediaErasure{}, err
	}
	streams, err := queries.ListTenantStreamsToDelete(ctx, commodoredb.ListTenantStreamsToDeleteParams{TenantID: tenantID, PageSize: mediaErasureStreams})
	if err != nil {
		return MediaErasure{}, err
	}
	for _, streamID := range streams {
		if err = fwdb.WithRetryablePostgresTx(ctx, s.dbFor(ctx), nil, func(tx *sql.Tx) error {
			return s.startStreamDeletionTx(ctx, tx, streamID, tenantID)
		}); err != nil {
			return MediaErasure{}, err
		}
	}
	if len(streams) > 0 {
		s.kickStreamCleanupOutbox()
	}
	pending, err := queries.CountTenantStreamRows(ctx, tenantID)
	if err != nil {
		return MediaErasure{}, err
	}

	var result MediaErasure
	if pending > 0 {
		result.Remaining = append(result.Remaining, MediaRemaining{Kind: "stream", Count: pending, Detail: "streams whose deletion has not finished"})
	}
	cells := make([]clusterFanoutTarget, len(request.MediaCells))
	for i, cell := range request.MediaCells {
		cells[i].clusterID = cell
	}
	var called sync.Map
	answers := dispatchTenantControlTargets(ctx, s, cells, func(ctx context.Context, client *foghornclient.GRPCClient, target clusterFanoutTarget) (*foghornpb.EraseTenantMediaResponse, error) {
		called.Store(target.clusterID, true)
		return client.EraseTenantMedia(ctx, request.ID, tenantID, operatorID, pending > 0)
	})
	var silent []string
	for i, answer := range answers {
		if _, found := called.Load(cells[i].clusterID); answer.err != nil && (!found || ingestCellUnreachable(answer.err)) {
			silent = append(silent, cells[i].clusterID)
		}
	}
	retired, err := queries.ListRetiredIngestCells(ctx, silent)
	if err != nil {
		return MediaErasure{}, err
	}
	for i, answer := range answers {
		cell := cells[i].clusterID
		if slices.Contains(retired, cell) {
			result.Unconfirmed = append(result.Unconfirmed, MediaRemaining{Cell: cell, Kind: "cell", Name: cell, Count: 1, Detail: "an operator retired the cell and it does not answer"})
			continue
		}
		if answer.err != nil {
			result.Remaining = append(result.Remaining, MediaRemaining{Cell: cell, Kind: "cell", Name: cell, Count: 1, Detail: "no answer: " + answer.err.Error()})
		}
		result.Remaining = append(result.Remaining, mediaRemaining(cell, answer.response.GetRemaining())...)
		result.Unconfirmed = append(result.Unconfirmed, mediaRemaining(cell, answer.response.GetUnconfirmed())...)
	}
	return result, nil
}

func mediaRemaining(cell string, items []*foghornpb.TenantMediaRemaining) []MediaRemaining {
	var out []MediaRemaining
	for _, item := range items {
		out = append(out, MediaRemaining{Cell: cell, Kind: item.GetKind(), Name: item.GetName(), Count: item.GetCount(), Detail: item.GetDetail()})
	}
	return out
}

// String names the thing with its cell, so that an operator finds it.
func (r MediaRemaining) String() string {
	place := r.Cell
	if place == "" {
		place = erasureStepCommodore
	}
	if r.Name != "" && r.Name != r.Cell {
		place += " " + r.Name
	}
	return fmt.Sprintf("%s: %d %s, %s", place, r.Count, r.Kind, r.Detail)
}

// tenantMediaCells lists every cell that can hold media, rows or keys of the
// account. An error means the list is not complete.
func (s *CommodoreServer) tenantMediaCells(ctx context.Context, tenantID string) ([]string, error) {
	clusters, err := commodoredb.New(s.dbFor(ctx)).ListTenantMediaClusters(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	targets, err := s.tenantCellTargets(ctx, tenantID, clusters)
	if err != nil {
		return nil, err
	}
	cells := make([]string, len(targets))
	for i, target := range targets {
		cells[i] = target.clusterID
	}
	slices.Sort(cells)
	return slices.Compact(cells), nil
}

// eraseTenantMediaStep does one media pass for the worker. What remains is a
// reason to wait and never a failure: uploads alone can arrive for half an hour.
func (s *CommodoreServer) eraseTenantMediaStep(ctx context.Context, claim tenantErasureClaim) (*erasurepb.EraseTenantDataResponse, error) {
	var eraser TenantMediaEraser = s
	if s.mediaEraser != nil {
		eraser = s.mediaEraser
	}
	result, err := eraser.EraseTenantMedia(ctx, claim.TenantID, claim.RequestedBy)
	if err != nil {
		return nil, err
	}
	out := &erasurepb.EraseTenantDataResponse{TenantId: claim.TenantID}
	for _, item := range result.Remaining {
		out.WaitingFor = append(out.WaitingFor, &erasurepb.ErasureBlocker{Code: erasureserver.WaitingMedia, Detail: item.String()})
	}
	for _, item := range result.Unconfirmed {
		out.Unconfirmed = append(out.Unconfirmed, item.String())
	}
	if len(result.Remaining) == 0 {
		none := int64(0)
		out.Done, out.RowsRemaining = true, &none
	}
	return out, nil
}
