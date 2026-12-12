package grpc

import (
	"context"
	"encoding/json"
	"math"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/federation"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	OperationsMetricWindow = 24 * time.Hour
	operationsNodeMaxAge   = 2 * time.Minute
)

func (s *FoghornGRPCServer) DiagnoseOperations(ctx context.Context, req *foghornpb.DiagnoseOperationsRequest) (*foghornpb.DiagnoseOperationsResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	switch seconds := req.GetWindowSeconds(); {
	case seconds < 0 || seconds > int64((7*24*time.Hour)/time.Second):
		return nil, status.Error(codes.InvalidArgument, "operation window must be between 1 second and 7 days")
	case seconds > 0:
		return s.OperationsSnapshot(ctx, time.Duration(seconds)*time.Second, req.GetGroups())
	default:
		return s.OperationsSnapshot(ctx, OperationsMetricWindow, req.GetGroups())
	}
}

// OperationsSnapshot is also the source of the locally published metrics.
// It returns aggregate counts rather than any tenant's inventory or event data.
func (s *FoghornGRPCServer) OperationsSnapshot(ctx context.Context, window time.Duration, groups []string) (*foghornpb.DiagnoseOperationsResponse, error) {
	if s.db == nil {
		return nil, status.Error(codes.Unavailable, "database not configured")
	}
	wanted := map[string]bool{"outbox": false, "queues": false, "pressure": false, "database": false, "transcode": false, "federation": false, "media": false}
	for _, group := range groups {
		if _, ok := wanted[group]; !ok {
			return nil, status.Error(codes.InvalidArgument, "unknown operations group")
		}
		wanted[group] = true
	}
	if len(groups) == 0 {
		for group := range wanted {
			wanted[group] = true
		}
	}
	now := time.Now().UTC()
	response := &foghornpb.DiagnoseOperationsResponse{ObservedAt: timestamppb.New(now), Unavailable: make(map[string]string)}
	q := foghorndb.New(s.db)
	since := now.Add(-window)
	if wanted["outbox"] {
		s.collectOperatorOutboxes(ctx, q, response)
		s.collectOperatorEdgeOutboxes(ctx, q, response, now)
	}
	if wanted["queues"] {
		s.collectOperatorQueues(ctx, q, response, since)
	}
	if wanted["pressure"] {
		s.collectOperatorPressure(ctx, q, response, now, since)
	}
	if wanted["database"] {
		s.collectOperatorPools(response)
	}
	if wanted["transcode"] || wanted["queues"] {
		s.collectOperatorProcessing(ctx, q, response, since, wanted)
	}
	if wanted["federation"] {
		mismatches, refusals := federation.PeerIdentityDiagnostics()
		addOperationSignal(response, "federation", s.instanceID, "peer_identity_mismatches_total", mismatches)
		addOperationSignal(response, "federation", s.instanceID, "peer_unary_refusals_total", refusals)
	}
	if wanted["media"] {
		var ids []string
		for _, node := range state.DefaultManager().GetAllNodesSnapshot().Nodes {
			if node.CapEdge || node.CapStorage {
				ids = append(ids, node.NodeID)
			}
		}
		versions, err := reportedNodeVersions(ctx, q, ids)
		if err != nil {
			s.operationUnavailable(response, "edge_versions", err)
		} else {
			for _, id := range ids {
				response.EdgeVersions = append(response.EdgeVersions, versions[id])
			}
		}
	}
	return response, nil
}

func (s *FoghornGRPCServer) collectOperatorEdgeOutboxes(ctx context.Context, q *foghorndb.Queries, report *foghornpb.DiagnoseOperationsResponse, now time.Time) {
	rows, err := q.ListOperatorEdgeDeliveryHealth(ctx, now.Add(-operationsNodeMaxAge))
	if err != nil {
		s.operationUnavailable(report, "edge_outboxes", err)
		return
	}
	for _, row := range rows {
		var sample *ipcpb.NodeDeliveryHealth
		if row.DeliveryHealth == "" || json.Unmarshal([]byte(row.DeliveryHealth), &sample) != nil || sample == nil {
			addOperationSignal(report, "outbox", row.NodeID, "edge_trigger_wal_pending", math.NaN())
			continue
		}
		addOperationSignal(report, "outbox", row.NodeID, "edge_trigger_wal_pending", float64(sample.GetTriggerWalPending()))
		addOperationSignal(report, "outbox", row.NodeID, "edge_trigger_wal_oldest_seconds", max(0, sample.GetTriggerWalOldestSeconds()))
		addOperationSignal(report, "outbox", row.NodeID, "edge_control_outbox_pending", float64(sample.GetControlOutboxPending()))
		addOperationSignal(report, "outbox", row.NodeID, "edge_control_outbox_oldest_seconds", max(0, sample.GetControlOutboxOldestSeconds()))
	}
}

func reportedNodeVersions(ctx context.Context, q *foghorndb.Queries, ids []string) (map[string]*foghornpb.ReportedNodeVersions, error) {
	versions := make(map[string]*foghornpb.ReportedNodeVersions, len(ids))
	for _, id := range ids {
		versions[id] = &foghornpb.ReportedNodeVersions{NodeId: id}
	}
	if len(ids) == 0 {
		return versions, nil
	}
	rows, err := q.ListComponentVersionsForNodes(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		switch row.Component {
		case "mist":
			versions[row.NodeID].Mist = row.CurrentVersion
		case "helmsman":
			versions[row.NodeID].Helmsman = row.CurrentVersion
		}
	}
	return versions, nil
}

func addOperationSignal(report *foghornpb.DiagnoseOperationsResponse, group, scope, name string, value float64) {
	signal := &foghornpb.OperationSignal{Group: group, Scope: scope, Name: name}
	if !math.IsNaN(value) && !math.IsInf(value, 0) {
		signal.Value = &value
	}
	report.Signals = append(report.Signals, signal)
}

func (s *FoghornGRPCServer) operationUnavailable(report *foghornpb.DiagnoseOperationsResponse, signal string, err error) {
	s.logger.WithError(err).WithField("signal", signal).Warn("Operator health data unavailable")
	report.Unavailable[signal] = "could not read current data"
}

func (s *FoghornGRPCServer) collectOperatorOutboxes(ctx context.Context, q *foghorndb.Queries, report *foghornpb.DiagnoseOperationsResponse) {
	rows, err := q.ListOperatorOutboxHealth(ctx)
	if err != nil {
		s.operationUnavailable(report, "outbox", err)
		return
	}
	for _, row := range rows {
		addOperationSignal(report, "outbox", row.Queue, "outbox_pending", float64(row.Pending))
		addOperationSignal(report, "outbox", row.Queue, "outbox_pending_with_errors", float64(row.WithErrors))
		addOperationSignal(report, "outbox", row.Queue, "outbox_oldest_pending_seconds", max(0, row.OldestSeconds))
	}
}

func (s *FoghornGRPCServer) collectOperatorQueues(ctx context.Context, q *foghorndb.Queries, report *foghornpb.DiagnoseOperationsResponse, since time.Time) {
	cleanup, err := q.GetOperatorCleanupHealth(ctx)
	if err != nil {
		s.operationUnavailable(report, "cleanup", err)
	} else {
		addOperationSignal(report, "queues", "staging_cleanup", "cleanup_pending", float64(cleanup.Pending))
		addOperationSignal(report, "queues", "staging_cleanup", "cleanup_pending_with_errors", float64(cleanup.WithErrors))
		addOperationSignal(report, "queues", "staging_cleanup", "cleanup_oldest_pending_seconds", max(0, cleanup.OldestSeconds))
	}
	chapters, err := q.GetOperatorChapterHealth(ctx, since)
	if err != nil {
		s.operationUnavailable(report, "chapter_finalize", err)
	} else {
		addOperationSignal(report, "queues", "dvr", "chapter_finalize_pending", float64(chapters.Pending))
		addOperationSignal(report, "queues", "dvr", "chapter_finalize_oldest_seconds", max(0, chapters.OldestSeconds))
		addOperationSignal(report, "queues", "dvr", "chapter_failed_source_missing", float64(chapters.MissingSource))
		addOperationSignal(report, "queues", "dvr", "chapter_failed_permanent", float64(chapters.PermanentFailure))
	}
}

func (s *FoghornGRPCServer) collectOperatorPressure(ctx context.Context, q *foghorndb.Queries, report *foghornpb.DiagnoseOperationsResponse, now, since time.Time) {
	dvr, err := q.GetOperatorDVRPressure(ctx, since)
	if err != nil {
		s.operationUnavailable(report, "dvr_pressure", err)
	} else {
		addOperationSignal(report, "pressure", "cell", "dvr_unuploaded_segments", float64(dvr.UnuploadedSegments))
		addOperationSignal(report, "pressure", "cell", "dvr_unuploaded_bytes", float64(dvr.UnuploadedBytes))
		addOperationSignal(report, "pressure", "cell", "dvr_oldest_unuploaded_seconds", max(0, dvr.OldestUnuploadedSeconds))
		addOperationSignal(report, "pressure", "cell", "dvr_uploaded_bytes_per_sec", float64(dvr.RecentlyUploadedBytes)/now.Sub(since).Seconds())
		addOperationSignal(report, "pressure", "cell", "dvr_lost_local_segments", float64(dvr.LostSegments))
	}
	nodes := state.DefaultManager().GetAllNodesSnapshot().Nodes
	for _, node := range nodes {
		if node.CapEdge || node.CapStorage {
			addOperatorNodePressure(report, node, now)
		}
	}
}

func addOperatorNodePressure(report *foghornpb.DiagnoseOperationsResponse, node state.EnhancedBalancerNodeSnapshot, now time.Time) {
	cpu, disk, egress := math.NaN(), math.NaN(), math.NaN()
	if !node.MetricsObservedAt.IsZero() && now.Sub(node.MetricsObservedAt) <= operationsNodeMaxAge {
		cpu = node.CPU / 100
		if node.DiskTotalBytes > 0 && node.DiskUsedBytes <= node.DiskTotalBytes {
			disk = float64(node.DiskUsedBytes) / float64(node.DiskTotalBytes)
		}
		if node.BWLimit > 0 && node.ObservedSource != 0 {
			egress = node.UpSpeed / node.BWLimit
		}
	}
	addOperationSignal(report, "pressure", node.NodeID, "edge_cpu_used_pct", cpu)
	addOperationSignal(report, "pressure", node.NodeID, "edge_disk_used_pct", disk)
	addOperationSignal(report, "pressure", node.NodeID, "edge_egress_used_pct", egress)
}

func (s *FoghornGRPCServer) collectOperatorPools(report *foghornpb.DiagnoseOperationsResponse) {
	if s.inventoryPools == nil {
		report.Unavailable["db_pool"] = "database pool reporting unavailable"
		return
	}
	for _, pool := range s.inventoryPools() {
		addOperationSignal(report, "database", pool.Name, "db_pool_waits_total", float64(pool.WaitCount))
		addOperationSignal(report, "database", pool.Name, "db_pool_wait_seconds_total", float64(pool.WaitDurationMs)/1000)
		if pool.MaxOpen > 0 {
			addOperationSignal(report, "database", pool.Name, "db_pool_in_use_pct", float64(pool.InUse)/float64(pool.MaxOpen))
		}
	}
}

func (s *FoghornGRPCServer) collectOperatorProcessing(ctx context.Context, q *foghorndb.Queries, report *foghornpb.DiagnoseOperationsResponse, since time.Time, wanted map[string]bool) {
	rows, err := q.ListOperatorProcessingHealth(ctx, since)
	if err != nil {
		s.operationUnavailable(report, "processing", err)
		return
	}
	byType := make(map[string]foghorndb.ListOperatorProcessingHealthRow)
	for _, row := range rows {
		byType[row.JobType] = row
	}
	for _, scope := range []struct{ kind, group string }{{"index", "queues"}, {"transcode", "transcode"}, {"process", "transcode"}} {
		if !wanted[scope.group] {
			continue
		}
		row := byType[scope.kind]
		addOperationSignal(report, scope.group, scope.kind, "processing_pending", float64(row.Pending))
		addOperationSignal(report, scope.group, scope.kind, "processing_running", float64(row.Running))
		addOperationSignal(report, scope.group, scope.kind, "processing_oldest_pending_seconds", max(0, row.OldestSeconds))
		addOperationSignal(report, scope.group, scope.kind, "processing_failed", float64(row.Failed))
		addOperationSignal(report, scope.group, scope.kind, "processing_completed", float64(row.Completed))
	}
}
