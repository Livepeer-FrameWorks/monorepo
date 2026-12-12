package cmd

import (
	"context"
	"strconv"

	bosunpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/bosun"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

func collectOperationsPurser(ctx context.Context, report *operationsReport) {
	client, cfg, cleanup, err := purserGRPCClientFromContext(ctx)
	if err != nil {
		report.Signals = append(report.Signals, operationsSignal{Service: "purser", Name: "purser", Status: "unknown", Detail: err.Error()})
		return
	}
	defer cleanup()
	defer client.Close()
	for _, kind := range []string{"wallets", "x402"} {
		err := recordDiagnosticRead(ctx, kind, "platform", "purser")
		if err == nil {
			rpc, cancel := adminRPCContext(ctx, cfg.Auth.JWT)
			switch kind {
			case "wallets":
				var wallets *purserpb.DiagnoseWalletsResponse
				wallets, err = client.DiagnoseWallets(rpc)
				if err == nil {
					appendOperationsWallets(report, purserWalletReport(wallets))
				}
			case "x402":
				var x402 *purserpb.DiagnoseX402Response
				x402, err = client.DiagnoseX402(rpc, report.WindowSeconds)
				if err == nil {
					appendOperationsX402(report, x402)
				}
			}
			cancel()
		}
		if err != nil {
			report.Signals = append(report.Signals, operationsSignal{Service: "purser", Group: kind, Name: kind, Status: "unknown", Detail: err.Error()})
		}
	}
}

func appendOperationsWallets(report *operationsReport, wallets walletDiagnosticReport) {
	if len(wallets.GasBalances) == 0 {
		report.Signals = append(report.Signals, operationsSignal{Service: "purser", Group: "wallets", Name: "gas_wallet", Status: "unknown", Detail: "no wallet samples"})
	}
	for _, wallet := range wallets.GasBalances {
		state := wallet.Status
		if state == "observed" {
			state = "unknown"
		}
		report.Signals = append(report.Signals, operationsSignal{Service: "purser", Group: "wallets", Scope: wallet.Network,
			Name: "gas_wallet_days_remaining", Value: wallet.DaysRemaining, Status: state, Detail: "balance " + wallet.BalanceWei + " wei"})
	}
	for name, raw := range map[string]string{"funding_committed_eth": wallets.CommittedWei, "funding_paid_eth": wallets.PaidWei} {
		if wei, err := strconv.ParseFloat(raw, 64); err == nil {
			appendOperationalNumber(report, "purser", "wallets", "livepeer", name, wei/1e18)
		}
	}
}

func appendOperationsX402(report *operationsReport, x402 *purserpb.DiagnoseX402Response) {
	for name, count := range map[string]uint64{
		"x402_authorization_conflicts_total": x402.GetAuthorizationConflictsSinceStart(),
		"x402_underpayments_total":           x402.GetUnderpaymentsSinceStart(),
		"x402_overpayments_total":            x402.GetOverpaymentsSinceStart(),
		"crypto_rpc_disagreements_total":     x402.GetCryptoRpcDisagreementsSinceStart(),
	} {
		appendOperationalNumber(report, "purser", "x402", "answering process", name, float64(count))
	}
	for _, deposits := range x402.GetPendingNativeDeposits() {
		appendOperationalNumber(report, "purser", "x402", deposits.GetNetwork()+"/"+deposits.GetStatus(), "native_eth_deposits_pending", float64(deposits.GetCount()))
	}
}

func appendOperationsWebhooks(report *operationsReport, webhooks *bosunpb.DiagnoseWebhookFleetResponse) {
	const group = "webhooks"
	appendOperationalNumber(report, "bosun", group, "fleet", "webhook_pending_retries", float64(webhooks.GetPendingRetries()))
	appendOperationalNumber(report, "bosun", group, "fleet", "webhook_oldest_retry_seconds", float64(webhooks.GetOldestRetrySeconds()))
	appendOperationalNumber(report, "bosun", group, "fleet", "webhook_deliveries_failed", float64(webhooks.GetDeliveriesFailed()))
	appendOperationalNumber(report, "bosun", group, "fleet", "webhook_deliveries_succeeded", float64(webhooks.GetDeliveriesSucceeded()))
	if total := webhooks.GetDeliveriesFailed() + webhooks.GetDeliveriesSucceeded(); total > 0 {
		appendOperationalNumber(report, "bosun", group, "fleet", "webhook_delivery_failure_ratio", float64(webhooks.GetDeliveriesFailed())/float64(total))
	}
}

func appendOperationalNumber(report *operationsReport, service, group, scope, name string, value float64) {
	report.Signals = append(report.Signals, operationsSignal{Service: service, Group: group, Scope: scope,
		Name: name, Value: &value, Status: operationStatus(name, value)})
}
