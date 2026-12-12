package cmd

import (
	"fmt"
	"io"
	"time"

	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

func newClusterDiagnoseX402Cmd() *cobra.Command {
	var since string
	cmd := &cobra.Command{
		Use:   "x402",
		Short: "Read x402 settlement, amount rejection, and crypto reconciliation signals",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			normalized, err := normalizeDuration(since)
			if err != nil {
				return err
			}
			window, err := time.ParseDuration(normalized)
			if err != nil || window < time.Second || window > 7*24*time.Hour {
				return fmt.Errorf("--since must be between 1 second and 7 days")
			}
			ctx := cmd.Context()
			if err = recordDiagnosticRead(ctx, "x402", "platform", "purser"); err != nil {
				return err
			}
			client, cfg, cleanup, err := purserGRPCClientFromContext(ctx)
			if err != nil {
				return err
			}
			defer cleanup()
			defer client.Close()
			rpc, cancel := adminRPCContext(ctx, cfg.Auth.JWT)
			defer cancel()
			report, err := client.DiagnoseX402(rpc, int64(window/time.Second))
			if err != nil {
				return err
			}
			return writeX402Diagnostics(cmd.OutOrStdout(), report, output == "json")
		},
	}
	cmd.Flags().StringVar(&since, "since", "24h", "window for x402 payment counts")
	return cmd
}

func writeX402Diagnostics(w io.Writer, report *purserpb.DiagnoseX402Response, jsonOutput bool) error {
	if jsonOutput {
		body, err := (protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}).Marshal(report)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(body))
		return err
	}
	fmt.Fprintf(w, "x402 payments since %s\n", inspectTime(report.GetSince()))
	for _, row := range report.GetPayments() {
		fmt.Fprintf(w, "  %s  %s  %d payments  %d cents\n", row.GetNetwork(), row.GetStatus(), row.GetCount(), row.GetAmountCents())
	}
	for _, row := range report.GetPendingNativeDeposits() {
		fmt.Fprintf(w, "  %s  %s  %d pending native ETH deposits\n", row.GetNetwork(), row.GetStatus(), row.GetCount())
	}
	_, err := fmt.Fprintf(w, "This Purser process  authorization conflicts=%d  underpayments=%d  overpayments=%d  crypto RPC disagreements=%d\n",
		report.GetAuthorizationConflictsSinceStart(), report.GetUnderpaymentsSinceStart(), report.GetOverpaymentsSinceStart(), report.GetCryptoRpcDisagreementsSinceStart())
	return err
}
