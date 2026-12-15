package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"frameworks/cli/internal/controlplane"
	"frameworks/cli/internal/releases"
	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/spf13/cobra"
)

type clusterOperationsOptions struct {
	service, compare string
	window           time.Duration
}

type operationsSignal struct {
	Service string   `json:"service"`
	Group   string   `json:"group"`
	Name    string   `json:"signal"`
	Scope   string   `json:"scope,omitempty"`
	Value   *float64 `json:"value,omitempty"`
	Delta   *float64 `json:"delta,omitempty"`
	Status  string   `json:"status"`
	Detail  string   `json:"detail,omitempty"`
}

type operationsReport struct {
	Version       int                `json:"version"`
	GeneratedAt   time.Time          `json:"generated_at"`
	WindowSeconds int64              `json:"window_seconds"`
	Signals       []operationsSignal `json:"signals"`
}

type operationThreshold struct{ amber, red float64 }

const minimumLargeAssetMistVersion = "v0.3.41"

// All thresholds trip at equality. These are service health indications, not
// admission or policy limits. Count and rate context travels with each report.
var operationThresholds = map[string]operationThreshold{
	"outbox_oldest_pending_seconds":      {amber: 300, red: 900},
	"edge_trigger_wal_oldest_seconds":    {amber: 300, red: 900},
	"edge_control_outbox_oldest_seconds": {amber: 300, red: 900},
	"outbox_pending_with_errors":         {amber: 1, red: 10},
	"cleanup_oldest_pending_seconds":     {amber: 3600, red: 86400},
	"cleanup_pending_with_errors":        {amber: 1, red: 10},
	"chapter_finalize_oldest_seconds":    {amber: 900, red: 3600},
	"chapter_failed_source_missing":      {amber: 1, red: 5},
	"chapter_failed_permanent":           {amber: 1, red: 1},
	"dvr_oldest_unuploaded_seconds":      {amber: 60, red: 300},
	"dvr_lost_local_segments":            {amber: 1, red: 1},
	"edge_cpu_used_pct":                  {amber: .80, red: .95},
	"edge_disk_used_pct":                 {amber: .80, red: .95},
	"edge_egress_used_pct":               {amber: .75, red: .85},
	"db_pool_in_use_pct":                 {amber: .80, red: .95},
	"processing_oldest_pending_seconds":  {amber: 900, red: 3600},
	"processing_failed":                  {amber: 1, red: 10},
	"peer_identity_mismatches_total":     {amber: 1, red: 1},
	"x402_authorization_conflicts_total": {amber: 1, red: 1},
	"webhook_oldest_retry_seconds":       {amber: 3600, red: 86400},
}

func attachClusterOperationsFlags(cmd *cobra.Command, opts *clusterOperationsOptions) {
	cmd.Flags().StringVar(&opts.service, "service", "", "only check the named Foghorn service")
	cmd.Flags().StringVar(&opts.compare, "compare", "", "compare against a saved operations JSON report")
	cmd.Flags().DurationVar(&opts.window, "since", 24*time.Hour, "lookback for failure counts and throughput rates")
}

func newClusterOperationsGroupCmd(group string) *cobra.Command {
	var opts clusterOperationsOptions
	cmd := &cobra.Command{
		Use:   group,
		Short: "Read Foghorn " + group + " health signals",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runClusterOperations(cmd, opts, []string{group})
		},
	}
	attachClusterOperationsFlags(cmd, &opts)
	return cmd
}

func runClusterOperations(cmd *cobra.Command, opts clusterOperationsOptions, groups []string) error {
	if opts.window < time.Second || opts.window > 7*24*time.Hour {
		return fmt.Errorf("--since must be between 1 second and 168 hours")
	}
	report := operationsReport{Version: 1, GeneratedAt: time.Now().UTC(), WindowSeconds: int64(opts.window / time.Second)}
	previous, err := readClusterOperationsComparison(opts.compare, report.WindowSeconds)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	cfg, err := operatorJWTControlContext()
	if err != nil {
		return err
	}
	jwt := cfg.Auth.JWT
	resolver := controlplane.NewResolver(cfg)
	defer resolver.Close()
	manifest, err := resolver.Manifest(ctx)
	if err != nil {
		return err
	}
	entries, err := tenantExportServices(manifest, opts.service)
	if err != nil {
		return err
	}
	request := &foghornpb.DiagnoseOperationsRequest{WindowSeconds: report.WindowSeconds, Groups: groups}
	// skewErr keeps a Foghorn's refusal of an RPC its release lacks, so a
	// report with nothing readable says which release is missing it.
	var skewErr error
	for _, entry := range entries {
		label := foghornEntryLabel(entry)
		client, connErr := diagnosticFoghornClient(ctx, resolver, cfg, entry)
		if connErr != nil {
			report.Signals = append(report.Signals, operationsSignal{Service: label, Name: "foghorn", Status: "unknown", Detail: connErr.Error()})
			continue
		}
		rpc, cancel := adminRPCContextTimeout(ctx, jwt, dvrDiagnoseRPCTimeout)
		cell, callErr := client.DiagnoseOperations(fhclient.WithOperatorBearer(rpc, jwt), request)
		cancel()
		_ = client.Close()
		if callErr != nil {
			state, detail, skewed := skewSignalStatus(callErr)
			if skewed && skewErr == nil {
				skewErr = callErr
			}
			report.Signals = append(report.Signals, operationsSignal{Service: label, Name: "foghorn", Status: state, Detail: detail})
			continue
		}
		appendOperationsCell(&report, label, cell)
	}
	if len(groups) == 0 && opts.service == "" {
		collectOperationsPurser(ctx, &report)
		webhooks, readErr := readWebhookFleet(ctx, report.WindowSeconds)
		if readErr != nil {
			report.Signals = append(report.Signals, operationsSignal{Service: "bosun", Group: "webhooks", Name: "webhook_ledger", Status: "unknown", Detail: readErr.Error()})
		} else {
			appendOperationsWebhooks(&report, webhooks)
		}
	}
	compareOperationsSignals(&report, previous)
	sort.Slice(report.Signals, func(i, j int) bool {
		return operationSignalKey(report.Signals[i]) < operationSignalKey(report.Signals[j])
	})
	if err = writeOperationsReport(cmd.OutOrStdout(), report, output == "json"); err != nil {
		return err
	}
	available := false
	for _, signal := range report.Signals {
		if signal.Status == "red" {
			return errors.New("one or more operational checks are red")
		}
		available = available || signal.Value != nil
	}
	if !available {
		if skewErr != nil {
			return fmt.Errorf("no operational signals could be read: %w", skewErr)
		}
		return errors.New("no operational signals could be read")
	}
	return nil
}

func compareOperationsSignals(report *operationsReport, previous map[string]float64) {
	for i := range report.Signals {
		signal := &report.Signals[i]
		if before, ok := previous[operationSignalKey(*signal)]; ok && signal.Value != nil {
			delta := *signal.Value - before
			signal.Delta = &delta
		}
	}
}

func appendOperationsCell(report *operationsReport, label string, cell *foghornpb.DiagnoseOperationsResponse) {
	for _, value := range cell.GetSignals() {
		signal := operationsSignal{Service: label, Group: value.GetGroup(), Name: value.GetName(), Scope: value.GetScope(), Value: value.Value, Status: "unknown"}
		if signal.Value != nil {
			signal.Status = operationStatus(signal.Name, *signal.Value)
		}
		report.Signals = append(report.Signals, signal)
	}
	for name, message := range cell.GetUnavailable() {
		report.Signals = append(report.Signals, operationsSignal{Service: label, Name: name, Status: "unknown", Detail: message})
	}
	for _, versions := range cell.GetEdgeVersions() {
		state, below := mistLargeAssetHealth(versions.GetMist())
		report.Signals = append(report.Signals, operationsSignal{Service: label, Group: "media", Scope: versions.GetNodeId(),
			Name: "mist_below_large_asset_version", Value: below, Status: state, Detail: versions.GetMist()})
		state = "observed"
		if versions.GetHelmsman() == "" {
			state = "unknown"
		}
		report.Signals = append(report.Signals, operationsSignal{Service: label, Group: "media", Scope: versions.GetNodeId(),
			Name: "helmsman_version", Status: state, Detail: versions.GetHelmsman()})
	}
}

func mistLargeAssetHealth(version string) (string, *float64) {
	version = "v" + strings.TrimPrefix(releases.StripGitDescribeSuffix(version), "v")
	if releases.ValidateVersion(version) != nil {
		return "unknown", nil
	}
	if releases.CompareSemver(version, minimumLargeAssetMistVersion) < 0 {
		below := 1.0
		return "red", &below
	}
	below := 0.0
	return "green", &below
}

func operationStatus(name string, value float64) string {
	threshold, ok := operationThresholds[name]
	switch {
	case !ok:
		return "observed"
	case value >= threshold.red:
		return "red"
	case value >= threshold.amber:
		return "amber"
	default:
		return "green"
	}
}

func operationSignalKey(signal operationsSignal) string {
	return signal.Service + "\x00" + signal.Group + "\x00" + signal.Scope + "\x00" + signal.Name
}

func readClusterOperationsComparison(path string, windowSeconds int64) (map[string]float64, error) {
	if path == "" {
		return nil, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var report operationsReport
	if err = json.NewDecoder(file).Decode(&report); err != nil {
		return nil, fmt.Errorf("read comparison report: %w", err)
	}
	if report.Version != 1 || report.WindowSeconds != windowSeconds {
		return nil, fmt.Errorf("comparison report requires the same version and --since window")
	}
	previous := make(map[string]float64)
	for _, signal := range report.Signals {
		if signal.Value != nil {
			previous[operationSignalKey(signal)] = *signal.Value
		}
	}
	return previous, nil
}

func writeOperationsReport(w io.Writer, report operationsReport, jsonOutput bool) error {
	if jsonOutput {
		return json.NewEncoder(w).Encode(report)
	}
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "SERVICE\tSCOPE\tSIGNAL\tVALUE\tDELTA\tSTATUS")
	for _, signal := range report.Signals {
		value, delta := "-", "-"
		if signal.Value != nil {
			value = fmt.Sprintf("%.4g", *signal.Value)
		}
		if signal.Delta != nil {
			delta = fmt.Sprintf("%+.4g", *signal.Delta)
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s %s\n", signal.Service, signal.Scope, signal.Name, value, delta, signal.Status, signal.Detail)
	}
	return table.Flush()
}
