package grpc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"frameworks/api_control/internal/database/commodoredb"
	foghornclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// stopRevokedStreamIngest runs before authority compilation, so an unavailable
// billing source cannot prevent delivery of an account's ingest revocation.
func (s *CommodoreServer) stopRevokedStreamIngest(ctx context.Context, tenantID, streamID string) error {
	name, err := commodoredb.New(s.dbFor(ctx)).GetRevokedStreamIngest(ctx, commodoredb.GetRevokedStreamIngestParams{TenantID: tenantID, StreamID: streamID})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.stopAccountIngest(ctx, tenantID, streamID, []string{name})
}

// stopAccountIngest contacts every recorded owning cell independently of the
// tenant's current entitlements. Any failed delivery leaves the durable work
// pending; repeated stop commands are safe. A cell an operator retired settles
// only when it cannot be reached: a retired cell that answers with an error
// still keeps the stop pending.
func (s *CommodoreServer) stopAccountIngest(ctx context.Context, tenantID, streamID string, names []string) error {
	var stillRevoked func(context.Context) (bool, error)
	if streamID != "" {
		stillRevoked = func(callCtx context.Context) (bool, error) {
			_, readErr := commodoredb.New(s.dbFor(ctx)).GetRevokedStreamIngest(callCtx, commodoredb.GetRevokedStreamIngestParams{TenantID: tenantID, StreamID: streamID})
			if errors.Is(readErr, sql.ErrNoRows) {
				return false, nil
			}
			return readErr == nil, readErr
		}
	}
	return s.stopStreamOnCells(ctx, tenantID, streamID, names, sharedauthority.ReasonAccountInactive, stillRevoked)
}

// stopStreamOnCells stops the named streams, or every stream of the tenant
// when names is empty, on each cell that ever held the stream or the tenant.
func (s *CommodoreServer) stopStreamOnCells(ctx context.Context, tenantID, streamID string, names []string, reason string, still func(context.Context) (bool, error)) error {
	return s.stopOnCells(ctx, tenantID, streamID, still, func(callCtx context.Context, client *foghornclient.GRPCClient) error {
		var err error
		if len(names) == 0 {
			_, _, err = client.TerminateTenantStreams(callCtx, tenantID, reason)
		} else {
			_, _, err = client.TerminateNamedTenantStreams(callCtx, tenantID, reason, names)
		}
		return err
	})
}

// stopOnCells calls stop on every cell that ever held the stream, or the tenant
// when streamID is empty. still, when set, is asked again on each cell, so a
// stop that is no longer wanted reaches no further cell.
func (s *CommodoreServer) stopOnCells(ctx context.Context, tenantID, streamID string, still func(context.Context) (bool, error), stop func(context.Context, *foghornclient.GRPCClient) error) error {
	cells, err := commodoredb.New(s.dbFor(ctx)).ListAccountIngestCells(ctx, commodoredb.ListAccountIngestCellsParams{TenantID: tenantID, StreamID: streamID})
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	failures := make([]error, len(cells))
	unreachable := make([]bool, len(cells))
	for i, cell := range cells {
		wg.Add(1)
		go func() {
			defer wg.Done()
			callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			client, resolveErr := s.resolveFoghornForClusterDirect(callCtx, cell)
			if resolveErr != nil {
				failures[i] = ingestStopCellError("resolve historical ingest", cell, resolveErr)
				unreachable[i] = true
				return
			}

			if still != nil {
				wanted, readErr := still(callCtx)
				if readErr != nil {
					failures[i] = readErr
					return
				}
				if !wanted {
					return
				}
			}
			if stopErr := stop(callCtx, client); stopErr != nil {
				failures[i] = ingestStopCellError("stop ingest on", cell, stopErr)
				unreachable[i] = ingestCellUnreachable(stopErr)
			}
		}()
	}
	wg.Wait()
	return s.settleRetiredIngestCells(ctx, tenantID, cells, failures, unreachable)
}

// settleRetiredIngestCells drops the failures of unreachable retired cells. A
// failed retirement read keeps every failure, so the stop stays pending.
func (s *CommodoreServer) settleRetiredIngestCells(ctx context.Context, tenantID string, cells []string, failures []error, unreachable []bool) error {
	var candidates []string
	for i, failure := range failures {
		if failure != nil && unreachable[i] {
			candidates = append(candidates, cells[i])
		}
	}
	if len(candidates) == 0 {
		return errors.Join(failures...)
	}
	retiredCells, err := commodoredb.New(s.dbFor(ctx)).ListRetiredIngestCells(ctx, candidates)
	if err != nil {
		return errors.Join(append(failures, fmt.Errorf("read retired ingest cells: %w", err))...)
	}
	retired := make(map[string]bool, len(retiredCells))
	for _, cell := range retiredCells {
		retired[cell] = true
	}
	for i, failure := range failures {
		if failure == nil || !unreachable[i] || !retired[cells[i]] {
			continue
		}
		failures[i] = nil
		s.logger.WithFields(logging.Fields{"tenant_id": tenantID, "cell": cells[i]}).WithError(failure).Info("Session stop settled for an unreachable retired cell")
	}
	return errors.Join(failures...)
}

// ingestCellUnreachable reports whether a call failed without the cell
// answering. Any answer, including Unimplemented, means the cell is running.
func ingestCellUnreachable(err error) bool {
	if grpcutil.StreamStopProgress(err) != nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded:
		return true
	default:
		return false
	}
}
