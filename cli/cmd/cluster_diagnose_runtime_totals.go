package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"frameworks/cli/internal/ux"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type runtimeTotalsClient interface {
	DiagnoseStreamRuntimeTotals(context.Context, *periscopepb.DiagnoseStreamRuntimeTotalsRequest) (*periscopepb.DiagnoseStreamRuntimeTotalsResponse, error)
}

func newClusterDiagnoseRuntimeTotalsCmd() *cobra.Command {
	var tenant string
	var since time.Duration
	var limit int
	cmd := &cobra.Command{Use: "runtime-totals --tenant-id <uuid>", Short: "Show a tenant's stream sessions: starts, ends, runtime against wall-clock span, and sessions counted more than once", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			tenant = strings.TrimSpace(tenant)
			if err := validateUUID(tenant); err != nil {
				return fmt.Errorf("--tenant-id: %w", err)
			}
			if err := recordDiagnosticRead(cmd.Context(), "runtime-totals", tenant, "periscope"); err != nil {
				return err
			}
			p, cfg, cleanup, err := periscopeGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer p.Close()
			return runRuntimeTotalsDiagnose(cmd.Context(), cmd.OutOrStdout(), p, cfg.Auth.JWT, tenant, since, limit, output == "json")
		}}
	cmd.Flags().StringVar(&tenant, "tenant-id", "", "tenant UUID (required)")
	cmd.Flags().DurationVar(&since, "since", 24*time.Hour, "sessions whose final was projected within this long")
	cmd.Flags().IntVar(&limit, "limit", 0, "most sessions to show, newest first (default 500, at most 5000)")
	return cmd
}

func runRuntimeTotalsDiagnose(ctx context.Context, w io.Writer, p runtimeTotalsClient, jwt, tenant string, since time.Duration, limit int, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	if err := validateUUID(tenant); err != nil {
		return fmt.Errorf("--tenant-id: %w", err)
	}
	if since <= 0 {
		return fmt.Errorf("--since must be positive")
	}
	if limit < 0 {
		return fmt.Errorf("--limit must not be negative")
	}
	ctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	d, err := p.DiagnoseStreamRuntimeTotals(ctx, &periscopepb.DiagnoseStreamRuntimeTotalsRequest{
		TenantId: tenant, Since: timestamppb.New(time.Now().Add(-since)), Limit: int32(min(limit, 1<<30)),
	})
	if err != nil {
		return fmt.Errorf("diagnose runtime totals: %w", err)
	}
	if jsonOutput {
		return writeProtoJSON(w, d)
	}
	ux.Heading(w, "Stream runtime totals for "+d.GetTenantId())
	fmt.Fprintf(w, "  sessions with a final projected since %s\n", d.GetSince().AsTime().UTC().Format(time.RFC3339))
	for _, s := range d.GetSessions() {
		fmt.Fprintf(w, "\n  %s stream=%s (%s) node=%s cluster=%s ingest_session=%s closed=%s\n", s.GetSessionKey(), s.GetStreamId(),
			dashIfEmpty(s.GetStreamName()), s.GetNodeId(), dashIfEmpty(s.GetClusterId()), dashIfEmpty(s.GetIngestSessionId()), dashIfEmpty(s.GetClosedReason()))
		fmt.Fprintf(w, "    %s to %s starts=%d ends=%d span=%ds runtime=%ds windows=%d\n",
			s.GetStartedAt().AsTime().UTC().Format(time.RFC3339), s.GetEndedAt().AsTime().UTC().Format(time.RFC3339),
			s.GetStarts(), s.GetEnds(), s.GetSpanSeconds(), s.GetRuntimeSeconds(), s.GetRuntimeWindows())
		if reasons := s.GetCountedMoreThanOnce(); len(reasons) > 0 {
			fmt.Fprintf(w, "    counted more than once: %s\n", strings.Join(reasons, ", "))
		}
	}
	fmt.Fprintf(w, "\n  %d of %d sessions counted more than once; span %ds, runtime %ds\n",
		d.GetSessionsCountedMoreThanOnce(), len(d.GetSessions()), d.GetSpanSeconds(), d.GetRuntimeSeconds())
	if d.GetTruncated() {
		fmt.Fprintln(w, "  more sessions than --limit; raise it or shorten --since")
	}
	return nil
}
