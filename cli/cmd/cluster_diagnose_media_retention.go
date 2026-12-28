package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"frameworks/cli/internal/controlplane"
	"frameworks/cli/pkg/inventory"
	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

type mediaRetentionAuditSource interface {
	Manifest(ctx context.Context) (*inventory.Manifest, error)
	AuditMediaRetention(ctx context.Context, entry string, req *foghornpb.AuditMediaRetentionRequest) (*foghornpb.AuditMediaRetentionResponse, error)
}

func newClusterDiagnoseMediaRetentionCmd() *cobra.Command {
	var service, tenant string
	cmd := &cobra.Command{
		Use:   "media-retention",
		Short: "List media whose retention is not the one the customer chose (read-only)",
		Long: `List the recordings, chapters, clips and uploads of every cell whose retention
date is not the one the customer chose: on the asset, on its stream or as the
account default, within the plan.

chosen=forever, or a date later than retention_until, means the media would go
too early. status=deleted means retention already removed it and its files are
not freed yet; "frameworks asset undelete" brings it back. chosen=unknown means
Commodore could not tell the choice; that media is kept. A retention date later
than the choice is not listed, because it may have been granted.
Requires a platform-operator login.`,
		Example: `  frameworks cluster diagnose media-retention
  frameworks cluster diagnose media-retention --tenant 5eed517e-ba5e-da7a-517e-ba5eda7a0001 --output json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			target := "all"
			if tenant != "" {
				parsed, err := uuid.Parse(strings.TrimSpace(tenant))
				if err != nil {
					return errors.New("--tenant must be a tenant UUID")
				}
				tenant, target = parsed.String(), parsed.String()
			}
			if err := recordDiagnosticRead(cmd.Context(), "media-retention", target, service); err != nil {
				return err
			}
			ctxCfg, err := activeContextWithAuth(cmd.Context())
			if err != nil {
				return err
			}
			live := &liveDVRDiagnosisSource{ctxCfg: ctxCfg, resolver: controlplane.NewResolver(ctxCfg)}
			defer live.resolver.Close()
			return runMediaRetentionDiagnose(cmd.Context(), cmd.OutOrStdout(), live, ctxCfg.Auth.JWT, service, tenant, output == "json")
		},
	}
	cmd.Flags().StringVar(&service, "service", "", "only this manifest Foghorn service entry (e.g. foghorn-eu)")
	cmd.Flags().StringVar(&tenant, "tenant", "", "only this tenant UUID")
	return cmd
}

func (s *liveDVRDiagnosisSource) AuditMediaRetention(ctx context.Context, entry string, req *foghornpb.AuditMediaRetentionRequest) (*foghornpb.AuditMediaRetentionResponse, error) {
	fh, err := s.foghornClient(ctx, entry)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	return fh.AuditMediaRetention(ctx, req)
}

type mediaRetentionMismatch struct {
	Tenant         string     `json:"tenant_id"`
	Hash           string     `json:"artifact_hash"`
	Type           string     `json:"artifact_type"`
	Recording      string     `json:"recording_hash,omitempty"`
	Status         string     `json:"status"`
	RetentionUntil time.Time  `json:"retention_until"`
	Choice         string     `json:"choice"` // forever | until | unknown
	ChosenUntil    *time.Time `json:"chosen_until,omitempty"`
}

// mediaRetentionCell is one cell's answer; with an error it holds what was read
// before it.
type mediaRetentionCell struct {
	FoghornService string                   `json:"foghorn_service"`
	Checked        int                      `json:"checked"`
	Mismatches     []mediaRetentionMismatch `json:"mismatches"`
	Error          string                   `json:"error,omitempty"`
}

func runMediaRetentionDiagnose(ctx context.Context, w io.Writer, src mediaRetentionAuditSource, jwt, service, tenant string, outputJSON bool) error {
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
	cells := make([]mediaRetentionCell, 0, len(entries))
	failed := 0
	for _, entry := range entries {
		cell := mediaRetentionCell{FoghornService: foghornEntryLabel(entry), Mismatches: []mediaRetentionMismatch{}}
		if err := auditMediaRetentionCell(ctx, src, jwt, entry, tenant, &cell); err != nil {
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
			renderMediaRetentionCell(w, cell)
		}
	}
	if failed > 0 {
		return fmt.Errorf("media retention diagnosis failed on %d of %d Foghorn entries", failed, len(entries))
	}
	return nil
}

func auditMediaRetentionCell(ctx context.Context, src mediaRetentionAuditSource, jwt, entry, tenant string, cell *mediaRetentionCell) error {
	for after := ""; ; {
		pageCtx, cancel := adminRPCContextTimeout(ctx, jwt, time.Minute)
		page, err := src.AuditMediaRetention(fhclient.WithOperatorBearer(pageCtx, jwt), entry, &foghornpb.AuditMediaRetentionRequest{TenantId: tenant, AfterArtifactHash: after})
		cancel()
		if err != nil {
			return err
		}
		cell.Checked += int(page.GetChecked())
		for _, m := range page.GetMismatches() {
			row := mediaRetentionMismatch{
				Tenant: m.GetTenantId(), Hash: m.GetArtifactHash(), Type: m.GetArtifactType(), Recording: m.GetRecordingHash(),
				Status: m.GetStatus(), RetentionUntil: m.GetRetentionUntil().AsTime(), Choice: "unknown",
			}
			switch {
			case m.GetChosenUntil() != nil:
				chosen := m.GetChosenUntil().AsTime()
				row.Choice, row.ChosenUntil = "until", &chosen
			case m.GetChoiceKnown():
				row.Choice = "forever"
			}
			cell.Mismatches = append(cell.Mismatches, row)
		}
		next := page.GetNextArtifactHash()
		if next == "" {
			return nil
		}
		if next <= after {
			return errors.New("the cell repeated a page")
		}
		after = next
	}
}

func renderMediaRetentionCell(w io.Writer, cell mediaRetentionCell) {
	_, _ = fmt.Fprintf(w, "\n%s\n", cell.FoghornService)
	for _, m := range cell.Mismatches {
		chosen := m.Choice
		if m.ChosenUntil != nil {
			chosen = m.ChosenUntil.Format(time.RFC3339)
		}
		_, _ = fmt.Fprintf(w, "  - %s %s tenant=%s status=%s retention_until=%s chosen=%s", m.Type, m.Hash, m.Tenant, m.Status, m.RetentionUntil.Format(time.RFC3339), chosen)
		if m.Recording != "" {
			_, _ = fmt.Fprintf(w, " recording=%s", m.Recording)
		}
		_, _ = fmt.Fprintln(w)
	}
	switch {
	case cell.Error != "":
		_, _ = fmt.Fprintf(w, "  failed after %d checked: %s\n", cell.Checked, cell.Error)
	case len(cell.Mismatches) == 0:
		_, _ = fmt.Fprintf(w, "  every retention is the customer's choice (%d with a date checked)\n", cell.Checked)
	default:
		_, _ = fmt.Fprintf(w, "  %d of %d with a date differ or are unknown\n", len(cell.Mismatches), cell.Checked)
	}
}
