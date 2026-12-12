package handlers

import (
	"context"
	"sort"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	walletRunwayWindow     = 24 * time.Hour
	walletRunwayMinSamples = 4 * time.Hour
	walletSampleMaxAge     = 15 * time.Minute
)

type walletBalancePoint struct {
	at  time.Time
	eth float64
}

func recordWalletBalancePoint(points []walletBalancePoint, point walletBalancePoint) []walletBalancePoint {
	if n := len(points); n > 0 {
		if !point.at.After(points[n-1].at) {
			return points
		}
		if point.at.Sub(points[n-1].at) > walletSampleMaxAge {
			points = points[:0]
		}
	}
	cutoff := point.at.Add(-walletRunwayWindow)
	first := sort.Search(len(points), func(i int) bool { return !points[i].at.Before(cutoff) })
	return append(points[first:], point)
}

func estimateWalletRunway(points []walletBalancePoint) (burn, runway *float64) {
	if len(points) < 2 {
		return nil, nil
	}
	latest := points[len(points)-1]
	window := latest.at.Sub(points[0].at)
	if window < walletRunwayMinSamples {
		return nil, nil
	}
	var drawdown float64
	for i := 1; i < len(points); i++ {
		drawdown += max(0, points[i-1].eth-points[i].eth)
	}
	if drawdown == 0 {
		return nil, nil
	}
	perDay := drawdown * 24 / window.Hours()
	remaining := max(0, latest.eth) / perDay
	return &perDay, &remaining
}

func (jm *JobManager) DiagnoseWallets(ctx context.Context) (*purserpb.DiagnoseWalletsResponse, error) {
	now := time.Now().UTC()
	since := now.Truncate(24 * time.Hour)
	totals, err := purserdb.New(jm.db).GetOperatorLivepeerFunding(ctx, purserdb.GetOperatorLivepeerFundingParams{SinceAt: since, RevertedPattern: fundingRevertedPattern})
	if err != nil {
		return nil, err
	}
	response := &purserpb.DiagnoseWalletsResponse{
		LivepeerFundingCommittedWei: totals.CommittedWei, LivepeerFundingPaidWei: totals.PaidWei, FundingSince: timestamppb.New(since),
	}
	monitor := jm.gasWalletMonitor
	if monitor == nil {
		return response, nil
	}
	monitor.mu.RLock()
	defer monitor.mu.RUnlock()
	for _, balance := range monitor.balances {
		row := &purserpb.OperatorWalletBalance{Network: balance.Network, BalanceWei: balance.BalanceWei, BalanceEth: balance.BalanceETH,
			ObservedAt: timestamppb.New(balance.UpdatedAt), Stale: now.Sub(balance.UpdatedAt) > walletSampleMaxAge, BalanceLow: balance.IsLow}
		if !row.Stale {
			row.BurnEthPerDay, row.DaysRemaining = estimateWalletRunway(monitor.samples[balance.Network])
		}
		response.GasBalances = append(response.GasBalances, row)
	}
	sort.Slice(response.GasBalances, func(i, j int) bool {
		return response.GasBalances[i].GetNetwork() < response.GasBalances[j].GetNetwork()
	})
	return response, nil
}
