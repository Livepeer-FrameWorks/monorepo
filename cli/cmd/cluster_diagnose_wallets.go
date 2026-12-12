package cmd

import (
	"encoding/json"
	"fmt"
	"io"

	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/spf13/cobra"
)

type walletReportRow struct {
	Network       string   `json:"network"`
	BalanceETH    float64  `json:"balance_eth"`
	BalanceWei    string   `json:"balance_wei"`
	ObservedAt    string   `json:"observed_at"`
	BurnETHPerDay *float64 `json:"burn_eth_per_day,omitempty"`
	DaysRemaining *float64 `json:"days_remaining,omitempty"`
	Status        string   `json:"status"`
}

type walletDiagnosticReport struct {
	GasBalances  []walletReportRow `json:"gas_balances"`
	FundingSince string            `json:"funding_since"`
	CommittedWei string            `json:"livepeer_funding_committed_wei"`
	PaidWei      string            `json:"livepeer_funding_paid_wei"`
}

func newClusterDiagnoseWalletsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "wallets",
		Short: "Read Purser gas-wallet balances, funding and estimated days remaining",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			client, cfg, cleanup, err := purserGRPCClientFromContext(ctx)
			if err != nil {
				return err
			}
			defer cleanup()
			defer client.Close()
			if err = requireOperatorSession(cfg.Auth.JWT); err != nil {
				return err
			}
			if auditErr := recordDiagnosticRead(ctx, "wallets", "platform", "purser"); auditErr != nil {
				return auditErr
			}
			rpc, cancel := adminRPCContext(ctx, cfg.Auth.JWT)
			defer cancel()
			response, err := client.DiagnoseWallets(rpc)
			if err != nil {
				return err
			}
			return writeWalletDiagnosticReport(cmd.OutOrStdout(), purserWalletReport(response), output == "json")
		},
	}
}

func purserWalletReport(input *purserpb.DiagnoseWalletsResponse) walletDiagnosticReport {
	report := walletDiagnosticReport{
		GasBalances: []walletReportRow{}, FundingSince: inspectTime(input.GetFundingSince()),
		CommittedWei: input.GetLivepeerFundingCommittedWei(), PaidWei: input.GetLivepeerFundingPaidWei(),
	}
	for _, wallet := range input.GetGasBalances() {
		status := "observed"
		switch {
		case wallet.GetStale():
			status = "unknown"
		case wallet.GetBalanceLow(), wallet.DaysRemaining != nil && wallet.GetDaysRemaining() < 1:
			status = "red"
		case wallet.DaysRemaining != nil && wallet.GetDaysRemaining() < 3:
			status = "amber"
		case wallet.DaysRemaining != nil:
			status = "green"
		}
		report.GasBalances = append(report.GasBalances, walletReportRow{Network: wallet.GetNetwork(), BalanceETH: wallet.GetBalanceEth(),
			BalanceWei: wallet.GetBalanceWei(), ObservedAt: inspectTime(wallet.GetObservedAt()), Status: status,
			BurnETHPerDay: wallet.BurnEthPerDay, DaysRemaining: wallet.DaysRemaining})
	}
	return report
}

func writeWalletDiagnosticReport(w io.Writer, report walletDiagnosticReport, jsonOutput bool) error {
	if jsonOutput {
		return json.NewEncoder(w).Encode(report)
	}
	if len(report.GasBalances) == 0 {
		fmt.Fprintln(w, "Gas wallet balances unavailable")
	}
	for _, row := range report.GasBalances {
		remaining := "unknown"
		if row.DaysRemaining != nil {
			remaining = fmt.Sprintf("%.2f days", *row.DaysRemaining)
		}
		fmt.Fprintf(w, "%s  %.6f ETH  %s  %s  observed %s\n", row.Network, row.BalanceETH, remaining, row.Status, row.ObservedAt)
	}
	_, err := fmt.Fprintf(w, "Livepeer funding since %s  committed=%s wei  paid=%s wei\n", report.FundingSince, report.CommittedWei, report.PaidWei)
	return err
}
