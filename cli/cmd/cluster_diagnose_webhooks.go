package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"frameworks/cli/internal/ux"
	bosunpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/bosun"
	"github.com/spf13/cobra"
)

type webhookDiagnosisClient interface {
	DiagnoseWebhooks(context.Context, string) (*bosunpb.DiagnoseWebhooksResponse, error)
}

func newClusterDiagnoseWebhooksCmd() *cobra.Command {
	var tenant, since string
	var fleet bool
	cmd := &cobra.Command{Use: "webhooks (--tenant-id <uuid> | --fleet)", Short: "Inspect webhook endpoints, recent failures, and pending retries", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			tenant = strings.TrimSpace(tenant)
			if fleet {
				if tenant != "" {
					return fmt.Errorf("--fleet and --tenant-id are mutually exclusive")
				}
				window, err := normalizeDuration(since)
				if err != nil {
					return err
				}
				duration, err := time.ParseDuration(window)
				if err != nil || duration < time.Second || duration > 7*24*time.Hour {
					return fmt.Errorf("--since must be between 1 second and 7 days")
				}
				seconds := int64(duration / time.Second)
				stats, err := readWebhookFleet(cmd.Context(), seconds)
				if err != nil {
					return err
				}
				report := operationsReport{Version: 1, GeneratedAt: time.Now().UTC(), WindowSeconds: seconds}
				appendOperationsWebhooks(&report, stats)
				return writeOperationsReport(cmd.OutOrStdout(), report, output == "json")
			}
			if cmd.Flags().Changed("since") {
				return fmt.Errorf("--since requires --fleet")
			}
			if err := validateUUID(tenant); err != nil {
				return fmt.Errorf("--tenant-id: %w", err)
			}
			if err := recordDiagnosticRead(cmd.Context(), "webhooks", tenant, "bosun"); err != nil {
				return err
			}
			cfg, err := activeContextWithAuth(cmd.Context())
			if err != nil {
				return err
			}
			p, cleanup, err := bosunGRPCClientFromContext(cmd.Context(), cfg)
			if err != nil {
				return err
			}
			defer cleanup()
			return runWebhooksDiagnose(cmd.Context(), cmd.OutOrStdout(), p, cfg.Auth.JWT, tenant, output == "json")
		}}
	cmd.Flags().StringVar(&tenant, "tenant-id", "", "tenant UUID for endpoint details")
	cmd.Flags().BoolVar(&fleet, "fleet", false, "report aggregate retry and delivery health")
	cmd.Flags().StringVar(&since, "since", "24h", "fleet delivery lookback")
	return cmd
}

func readWebhookFleet(ctx context.Context, seconds int64) (*bosunpb.DiagnoseWebhookFleetResponse, error) {
	cfg, err := activeContextWithAuth(ctx)
	if err != nil {
		return nil, err
	}
	if err = recordDiagnosticRead(ctx, "webhook-fleet", "platform", "bosun"); err != nil {
		return nil, err
	}
	client, cleanup, err := bosunGRPCClientFromContext(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	defer client.Close()
	rpc, cancel := adminRPCContext(ctx, cfg.Auth.JWT)
	defer cancel()
	return client.DiagnoseWebhookFleet(rpc, seconds)
}

func runWebhooksDiagnose(ctx context.Context, w io.Writer, p webhookDiagnosisClient, jwt, tenant string, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	ctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	d, err := p.DiagnoseWebhooks(ctx, tenant)
	if err != nil {
		return fmt.Errorf("diagnose webhooks: %w", err)
	}
	if jsonOutput {
		return writeProtoJSON(w, d)
	}
	ux.Heading(w, "Webhooks for "+d.GetTenantId())
	for _, item := range d.GetEndpoints() {
		ep := item.GetEndpoint()
		fmt.Fprintf(w, "\n  %s %s state=%s disabled_reason=%s failures=%d events=%s\n", ep.GetId(), ep.GetUrl(), ep.GetStatus(), ep.GetDisabledReason(), ep.GetConsecutiveFailures(), strings.Join(ep.GetEventTypes(), ","))
		fmt.Fprintf(w, "  last_success=%s last_failure=%s deliveries=%d of %d\n", formatOptionalTime(ep.GetLastSuccessAt()), formatOptionalTime(ep.GetLastFailureAt()), len(item.GetDeliveries()), item.GetDeliveryCount())
		for _, d := range item.GetDeliveries() {
			fmt.Fprintf(w, "    %s event=%s status=%s attempts=%d http=%d error=%s next=%s\n", d.GetId(), d.GetEventType(), d.GetStatus(), d.GetAttempts(), d.GetLastStatusCode(), dashIfEmpty(d.GetLastErrorClass()), formatOptionalTime(d.GetNextAttemptAt()))
		}
	}
	if len(d.GetEndpoints()) == 0 {
		fmt.Fprintln(w, "  No endpoints configured.")
	}
	return nil
}
