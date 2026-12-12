package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/periscope"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
)

const playbackQoeSampleSize = 200

type playbackQoeEdge struct {
	NodeID           string `json:"node_id,omitempty"`
	Cell             string `json:"serving_cluster_id,omitempty"`
	Sessions         int    `json:"sessions"`
	StartupFailures  int    `json:"startup_failures"`
	PlaybackFailures int    `json:"playback_failures"`
	PlayedUnderTen   int    `json:"played_under_ten_seconds"`
	SeekWaitMS       uint64 `json:"seek_wait_ms"`
}

type playbackQoeReport struct {
	PlaybackID      string            `json:"playback_id"`
	From            time.Time         `json:"from"`
	To              time.Time         `json:"to"`
	TotalSessions   int32             `json:"total_sessions"`
	SampledSessions int               `json:"sampled_sessions"`
	Truncated       bool              `json:"truncated"`
	Edges           []playbackQoeEdge `json:"edges"`
}

func runPlaybackQoe(ctx context.Context, w io.Writer, stream, asset string, since time.Duration, jsonOutput bool) error {
	if (stream == "") == (asset == "") {
		return fmt.Errorf("--qoe requires exactly one of --stream or --asset")
	}
	if since < time.Second || since > 90*24*time.Hour {
		return fmt.Errorf("--since must be between 1 second and 90 days")
	}
	cm, cfg, cleanup, err := commodoreGRPCClientFromContext(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	defer cm.Close()
	if err = requireOperatorSession(cfg.Auth.JWT); err != nil {
		return err
	}
	target := stream
	if asset != "" {
		target = asset
	}
	rpc, cancel := adminRPCContext(ctx, cfg.Auth.JWT)
	defer cancel()
	if err = cm.AdminRecordDiagnosticRead(rpc, &commodorepb.AdminRecordDiagnosticReadRequest{Kind: "playback", TargetId: target, Service: "periscope"}); err != nil {
		return diagnosticAccessError("playback", err)
	}
	var tenant, playbackID string
	if asset != "" {
		resolved, resolveErr := cm.AdminResolveAsset(rpc, &commodorepb.AdminResolveAssetRequest{Identifier: asset})
		if resolveErr != nil {
			return resolveErr
		}
		tenant, playbackID = resolved.GetTenantId(), resolved.GetPlaybackId()
	} else {
		resolved, resolveErr := cm.DiagnoseStream(rpc, stream)
		if resolveErr != nil {
			return resolveErr
		}
		tenant, playbackID = resolved.GetTenantId(), resolved.GetPlaybackId()
	}
	if tenant == "" || playbackID == "" {
		return fmt.Errorf("media catalog did not provide a tenant and playback ID")
	}
	client, _, clientCleanup, err := periscopeGRPCClientFromContext(ctx)
	if err != nil {
		return err
	}
	defer clientCleanup()
	defer client.Close()
	// The operator's audited Commodore resolution supplies the tenant filter.
	// Periscope's service credential performs this read outside the operator's own tenant.
	query, finishQuery := context.WithTimeout(ctx, 15*time.Second)
	defer finishQuery()
	now := time.Now().UTC()
	window := periscope.TimeRangeOpts{StartTime: now.Add(-since), EndTime: now}
	data, err := client.GetSessionQoeDetailPage(query, tenant, playbackID, &window, &commonpb.CursorPaginationRequest{First: playbackQoeSampleSize})
	if err != nil {
		return fmt.Errorf("read Periscope player telemetry: %w", err)
	}
	return writePlaybackQoe(w, playbackQoeFromSessions(playbackID, window, data), jsonOutput)
}

func playbackQoeFromSessions(playbackID string, window periscope.TimeRangeOpts, input *periscopepb.GetSessionQoeDetailResponse) playbackQoeReport {
	out := playbackQoeReport{PlaybackID: playbackID, From: window.StartTime, To: window.EndTime,
		TotalSessions: input.GetPagination().GetTotalCount(), SampledSessions: len(input.GetSessions()),
		Truncated: input.GetPagination().GetHasNextPage(), Edges: []playbackQoeEdge{}}
	type edgeKey struct{ cell, node string }
	byEdge := make(map[edgeKey]*playbackQoeEdge)
	for _, session := range input.GetSessions() {
		key := edgeKey{cell: session.GetServingClusterId(), node: session.GetNodeId()}
		edge := byEdge[key]
		if edge == nil {
			edge = &playbackQoeEdge{NodeID: key.node, Cell: key.cell}
			byEdge[key] = edge
		}
		edge.Sessions++
		if session.GetFatalError() {
			if session.GetFirstFrame() {
				edge.PlaybackFailures++
			} else {
				edge.StartupFailures++
			}
		}
		if session.GetFirstFrame() && session.GetPlayedMs() < 10_000 {
			edge.PlayedUnderTen++
		}
		edge.SeekWaitMS += session.GetSeekWaitMs()
	}
	for _, edge := range byEdge {
		out.Edges = append(out.Edges, *edge)
	}
	sort.Slice(out.Edges, func(i, j int) bool {
		a, b := out.Edges[i], out.Edges[j]
		if a.Cell == b.Cell {
			return a.NodeID < b.NodeID
		}
		return a.Cell < b.Cell
	})
	return out
}

func writePlaybackQoe(w io.Writer, report playbackQoeReport, jsonOutput bool) error {
	if jsonOutput {
		return json.NewEncoder(w).Encode(report)
	}
	if report.SampledSessions == 0 {
		_, err := fmt.Fprintf(w, "No player telemetry for %s in this window.\n", report.PlaybackID)
		return err
	}
	fmt.Fprintf(w, "%s  %d sampled of %d reported sessions\n", report.PlaybackID, report.SampledSessions, report.TotalSessions)
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "CELL\tEDGE\tSESSIONS\tSTART FAILURES\tPLAYBACK FAILURES\tPLAYED <10s\tSEEK WAIT (ms)")
	for _, edge := range report.Edges {
		fmt.Fprintf(table, "%s\t%s\t%d\t%d\t%d\t%d\t%d\n", dashIfEmpty(edge.Cell), dashIfEmpty(edge.NodeID), edge.Sessions,
			edge.StartupFailures, edge.PlaybackFailures, edge.PlayedUnderTen, edge.SeekWaitMS)
	}
	return table.Flush()
}
