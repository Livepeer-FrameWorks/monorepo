package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"frameworks/cli/internal/controlplane"
	"frameworks/cli/pkg/inventory"
	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

// inventoryDiagnosisSource is what `cluster diagnose inventory` reads. An empty entry is the context's single
// Foghorn endpoint (local access).
type inventoryDiagnosisSource interface {
	Manifest(ctx context.Context) (*inventory.Manifest, error)
	DiagnoseInventory(ctx context.Context, entry string) (*foghornpb.DiagnoseInventoryResponse, error)
}

func newClusterDiagnoseInventoryCmd() *cobra.Command {
	var service string
	cmd := &cobra.Command{
		Use:   "inventory",
		Short: "Show durable node inventory and database pool state in every cell",
		Long: `Show, for every cell, the state of each node's durable file-copy inventory and
of each Foghorn replica's database pools.

Per node: how long ago its copies were last made present, the last inventory
write with its kind and result, failed writes counted by kind (timeout,
commit_restart, serialization, deadlock, connection, other), writes replayed
after YugabyteDB refused their COMMIT for a restart, and the copies held.
Per replica: each database pool's connections in use, open and idle, and how
often and how long callers waited for a connection since the replica started.

The replica that answers reports itself as it is now and its peers from the
report each publishes every 15 seconds. Reads only. Requires a
platform-operator login.`,
		Example: `  frameworks cluster diagnose inventory
  frameworks cluster diagnose inventory --service foghorn-us --output json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			target := "all-cells"
			if service != "" {
				target = service
			}
			if err := recordDiagnosticRead(cmd.Context(), "inventory", target, service); err != nil {
				return err
			}
			ctxCfg, err := activeContextWithAuth(cmd.Context())
			if err != nil {
				return err
			}
			live := &liveDVRDiagnosisSource{ctxCfg: ctxCfg, resolver: controlplane.NewResolver(ctxCfg)}
			defer live.resolver.Close()
			return runInventoryDiagnose(cmd.Context(), cmd.OutOrStdout(), live, ctxCfg.Auth.JWT, service, output == "json")
		},
	}
	cmd.Flags().StringVar(&service, "service", "", "only this manifest Foghorn service entry (e.g. foghorn-eu)")
	return cmd
}

func (s *liveDVRDiagnosisSource) DiagnoseInventory(ctx context.Context, entry string) (*foghornpb.DiagnoseInventoryResponse, error) {
	fh, err := s.foghornClient(ctx, entry)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	return fh.DiagnoseInventory(ctx)
}

// inventoryCell is one cell's answer, or why there is none.
type inventoryCell struct {
	FoghornService string          `json:"foghorn_service"`
	Diagnosis      json.RawMessage `json:"diagnosis,omitempty"`
	Error          string          `json:"error,omitempty"`

	response *foghornpb.DiagnoseInventoryResponse
}

func runInventoryDiagnose(ctx context.Context, w io.Writer, src inventoryDiagnosisSource, jwt, service string, outputJSON bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	manifest, err := src.Manifest(ctx)
	if err != nil {
		return err
	}
	entries, err := mediaIndexFoghornEntries(manifest, strings.TrimSpace(service))
	if err != nil {
		return err
	}
	cells := make([]inventoryCell, 0, len(entries))
	failed := 0
	for _, entry := range entries {
		cell := inventoryCell{FoghornService: foghornEntryLabel(entry)}
		dctx, cancel := adminRPCContextTimeout(ctx, jwt, time.Minute)
		cell.response, err = src.DiagnoseInventory(fhclient.WithOperatorBearer(dctx, jwt), entry)
		cancel()
		if err == nil && outputJSON {
			cell.Diagnosis, err = protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(cell.response)
		}
		if err != nil {
			cell.Error = err.Error()
			failed++
		}
		cells = append(cells, cell)
	}
	if outputJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(cells); err != nil {
			return err
		}
	} else {
		for _, cell := range cells {
			renderInventoryCell(w, cell)
		}
	}
	if failed > 0 {
		return fmt.Errorf("inventory diagnosis failed on %d of %d Foghorn entries", failed, len(entries))
	}
	return nil
}

func renderInventoryCell(w io.Writer, cell inventoryCell) {
	_, _ = fmt.Fprintf(w, "\n%s\n", cell.FoghornService)
	if cell.Error != "" {
		_, _ = fmt.Fprintf(w, "  failed: %s\n", cell.Error)
		return
	}
	d := cell.response
	if d.GetPeersError() != "" {
		_, _ = fmt.Fprintf(w, "  peer reports unreadable: %s\n", d.GetPeersError())
	}
	for _, r := range d.GetReplicas() {
		label := fmt.Sprintf("report %s old", inventoryDuration(r.GetReportAgeMs()))
		if r.GetAnswering() {
			label = "answering"
		}
		_, _ = fmt.Fprintf(w, "  replica %s (%s)\n", r.GetReplicaId(), label)
		for _, p := range r.GetPools() {
			_, _ = fmt.Fprintf(w, "    %s: in_use=%d/%d open=%d idle=%d waits=%d wait_time=%s\n", p.GetName(), p.GetInUse(), p.GetMaxOpen(), p.GetOpen(), p.GetIdle(), p.GetWaitCount(), inventoryDuration(p.GetWaitDurationMs()))
		}
	}
	_, _ = fmt.Fprintf(w, "  nodes (%d)\n", len(d.GetNodes()))
	for _, n := range d.GetNodes() {
		presence := "never"
		if n.GetPresenceAgeMs() >= 0 {
			presence = inventoryDuration(n.GetPresenceAgeMs())
		}
		lastWrite := "none"
		if n.GetLastWriteResult() != "" {
			lastWrite = n.GetLastWriteKind() + "/" + n.GetLastWriteResult()
		}
		_, _ = fmt.Fprintf(w, "  - %s replica=%s presence_age=%s copies=%d last_write=%s", n.GetNodeId(), n.GetReplicaId(), presence, n.GetCopiesHeld(), lastWrite)
		if versions := n.GetComponentVersions(); versions != nil {
			mistHealth, _ := mistLargeAssetHealth(versions.GetMist())
			_, _ = fmt.Fprintf(w, " mist=%q helmsman=%q large_asset_support=%s", versions.GetMist(), versions.GetHelmsman(), mistHealth)
		}
		if len(n.GetFailures()) > 0 {
			parts := make([]string, 0, len(n.GetFailures()))
			for _, f := range n.GetFailures() {
				parts = append(parts, fmt.Sprintf("%s:%d", f.GetKind(), f.GetCount()))
			}
			_, _ = fmt.Fprintf(w, " failures=%s", strings.Join(parts, ","))
		}
		if n.GetCommitRestartReplays() > 0 || len(n.GetFailures()) > 0 {
			_, _ = fmt.Fprintf(w, " commit_restart_replays=%d", n.GetCommitRestartReplays())
		}
		if n.GetLastWriteError() != "" {
			_, _ = fmt.Fprintf(w, " error=%q", n.GetLastWriteError())
		}
		_, _ = fmt.Fprintln(w)
	}
}

// inventoryDuration renders milliseconds as a Go duration rounded to 100 ms.
func inventoryDuration(ms int64) string {
	return (time.Duration(ms) * time.Millisecond).Round(100 * time.Millisecond).String()
}
