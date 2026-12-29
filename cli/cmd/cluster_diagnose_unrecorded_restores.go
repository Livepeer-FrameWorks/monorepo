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
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

// unrecordedRestoreSource is what `cluster diagnose unrecorded-restores`
// reads. An empty entry is the context's single Foghorn endpoint.
type unrecordedRestoreSource interface {
	Manifest(ctx context.Context) (*inventory.Manifest, error)
	ListUnrecordedRestoreChapters(ctx context.Context, entry string, req *foghornpb.ListUnrecordedRestoreChaptersRequest) (*foghornpb.ListUnrecordedRestoreChaptersResponse, error)
}

func newClusterDiagnoseUnrecordedRestoresCmd() *cobra.Command {
	var service string
	var limit int32
	cmd := &cobra.Command{
		Use:   "unrecorded-restores",
		Short: "List DVR chapters whose restored media holds no segment on record yet",
		Long: `List, for every cell, the DVR chapters whose media an operator restore
replaced while no record says which recorded segments the restored file
holds. Reclaim keeps every segment copy of such a chapter. Record them with
"frameworks asset restore-segments <dvr-hash> --apply" for each recording
listed. The command only reads. Requires a platform-operator login.`,
		Example: `  frameworks cluster diagnose unrecorded-restores
  frameworks cluster diagnose unrecorded-restores --service foghorn-us --output json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if limit < 1 || limit > 1000 {
				return errors.New("--limit must be between 1 and 1000")
			}
			if err := recordDiagnosticRead(cmd.Context(), "dvr", "unrecorded-restores", service); err != nil {
				return err
			}
			ctxCfg, err := activeContextWithAuth(cmd.Context())
			if err != nil {
				return err
			}
			live := &liveDVRDiagnosisSource{ctxCfg: ctxCfg, resolver: controlplane.NewResolver(ctxCfg)}
			defer live.resolver.Close()
			return runUnrecordedRestoreDiagnose(cmd.Context(), cmd.OutOrStdout(), live, ctxCfg.Auth.JWT, service,
				&foghornpb.ListUnrecordedRestoreChaptersRequest{Limit: limit}, output == "json")
		},
	}
	cmd.Flags().StringVar(&service, "service", "", "only this manifest Foghorn service entry (e.g. foghorn-eu)")
	cmd.Flags().Int32Var(&limit, "limit", 100, "most chapters to list per cell")
	return cmd
}

func (s *liveDVRDiagnosisSource) ListUnrecordedRestoreChapters(ctx context.Context, entry string, req *foghornpb.ListUnrecordedRestoreChaptersRequest) (*foghornpb.ListUnrecordedRestoreChaptersResponse, error) {
	fh, err := s.foghornClient(ctx, entry)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	return fh.ListUnrecordedRestoreChapters(ctx, req)
}

// unrecordedRestoreCell is one cell's answer, or why there is none.
type unrecordedRestoreCell struct {
	FoghornService string          `json:"foghorn_service"`
	Listing        json.RawMessage `json:"listing,omitempty"`
	Error          string          `json:"error,omitempty"`

	response *foghornpb.ListUnrecordedRestoreChaptersResponse
}

func runUnrecordedRestoreDiagnose(ctx context.Context, w io.Writer, src unrecordedRestoreSource, jwt, service string, req *foghornpb.ListUnrecordedRestoreChaptersRequest, outputJSON bool) error {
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
	cells := make([]unrecordedRestoreCell, 0, len(entries))
	failed := 0
	for _, entry := range entries {
		cell := unrecordedRestoreCell{FoghornService: foghornEntryLabel(entry)}
		dctx, cancel := adminRPCContextTimeout(ctx, jwt, time.Minute)
		cell.response, err = src.ListUnrecordedRestoreChapters(withOperatorBearer(dctx, jwt), entry, req)
		cancel()
		if err == nil && outputJSON {
			cell.Listing, err = protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(cell.response)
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
			renderUnrecordedRestoreCell(w, cell)
		}
	}
	if failed > 0 {
		return fmt.Errorf("unrecorded restore listing failed on %d of %d Foghorn entries", failed, len(entries))
	}
	return nil
}

func renderUnrecordedRestoreCell(w io.Writer, cell unrecordedRestoreCell) {
	_, _ = fmt.Fprintf(w, "\n%s\n", cell.FoghornService)
	if cell.Error != "" {
		_, _ = fmt.Fprintf(w, "  failed: %s\n", cell.Error)
		return
	}
	chapters := cell.response.GetChapters()
	if len(chapters) == 0 {
		_, _ = fmt.Fprintln(w, "  no chapter with an unrecorded restore")
		return
	}
	recordings := map[string]bool{}
	for _, c := range chapters {
		recordings[c.GetDvrHash()] = true
		_, _ = fmt.Fprintf(w, "  - dvr %s chapter %s tenant=%s restored=%s duration=%dms\n", c.GetDvrHash(), c.GetChapterId(), c.GetTenantId(),
			c.GetRestoredAt().AsTime().UTC().Format(time.RFC3339), c.GetRestoredDurationMs())
	}
	_, _ = fmt.Fprintf(w, "  %d chapters in %d recordings; record them with: frameworks asset restore-segments <dvr-hash> --apply\n", len(chapters), len(recordings))
	if cell.response.GetTruncated() {
		_, _ = fmt.Fprintln(w, "  more chapters than --limit; raise it or record these first")
	}
}
