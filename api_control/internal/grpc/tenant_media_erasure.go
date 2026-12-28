package grpc

import (
	"context"
	"database/sql"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	foghornclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	fwdb "github.com/Livepeer-FrameWorks/monorepo/pkg/database"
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
// when a pass returns no item and no error. It needs the account's stream and
// asset rows in Commodore, so it completes before those are erased.
type TenantMediaEraser interface {
	EraseTenantMedia(ctx context.Context, tenantID, operatorID string) ([]MediaRemaining, error)
}

// MediaRemaining is one thing that is still there after a pass.
type MediaRemaining struct {
	// Cell is empty for what Commodore itself holds.
	Cell string
	// Kind is a kind of foghorn.TenantMediaRemaining, or cell for a cell that did
	// not answer and cell_list when not every cell of the account is known.
	Kind   string
	Name   string
	Count  int64
	Detail string
}

var _ TenantMediaEraser = (*CommodoreServer)(nil)

// EraseTenantMedia does one bounded pass that deletes the account's streams and
// has every cell that can hold its media erase the account. It is safe to
// repeat. An error means the pass did not reach the cells.
func (s *CommodoreServer) EraseTenantMedia(ctx context.Context, tenantID, operatorID string) ([]MediaRemaining, error) {
	blockers, err := s.erasureBlockers(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if len(blockers) > 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "the media of this account cannot be erased: %s", blockers[0].GetDetail())
	}
	ctx, cancel := context.WithTimeout(ctx, mediaErasureTime)
	defer cancel()
	queries := commodoredb.New(s.db)
	streams, err := queries.ListTenantStreamsToDelete(ctx, commodoredb.ListTenantStreamsToDeleteParams{TenantID: tenantID, PageSize: mediaErasureStreams})
	if err != nil {
		return nil, err
	}
	for _, streamID := range streams {
		if err = fwdb.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
			return s.startStreamDeletionTx(ctx, tx, streamID, tenantID)
		}); err != nil {
			return nil, err
		}
	}
	if len(streams) > 0 {
		s.kickStreamCleanupOutbox()
	}
	pending, err := queries.CountTenantStreamRows(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	clusters, err := queries.ListTenantMediaClusters(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	var remaining []MediaRemaining
	if pending > 0 {
		remaining = append(remaining, MediaRemaining{Kind: "stream", Count: pending, Detail: "streams whose deletion has not finished"})
	}
	cells, err := s.tenantCellTargets(ctx, tenantID, clusters)
	if err != nil {
		remaining = append(remaining, MediaRemaining{Kind: "cell_list", Count: 1, Detail: err.Error()})
	}
	answers := dispatchTenantControl(ctx, s, cells, func(ctx context.Context, client *foghornclient.GRPCClient) ([]*foghornpb.TenantMediaRemaining, error) {
		return client.EraseTenantMedia(ctx, tenantID, operatorID, pending > 0)
	})
	for i, answer := range answers {
		cell := cells[i].clusterID
		if answer.err != nil {
			remaining = append(remaining, MediaRemaining{Cell: cell, Kind: "cell", Name: cell, Count: 1, Detail: "no answer: " + answer.err.Error()})
		}
		for _, item := range answer.response {
			remaining = append(remaining, MediaRemaining{Cell: cell, Kind: item.GetKind(), Name: item.GetName(), Count: item.GetCount(), Detail: item.GetDetail()})
		}
	}
	return remaining, nil
}
