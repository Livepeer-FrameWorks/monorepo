package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"frameworks/cli/internal/controlplane"
	"frameworks/cli/pkg/inventory"
	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

// mediaIndexDiagnosisSource is what `cluster diagnose media-indexes` reads. An empty entry is the
// context's single Foghorn endpoint (local access).
type mediaIndexDiagnosisSource interface {
	Manifest(ctx context.Context) (*inventory.Manifest, error)
	DiagnoseMediaIndexes(ctx context.Context, entry string, req *foghornpb.DiagnoseMediaIndexesRequest) (*foghornpb.DiagnoseMediaIndexesResponse, error)
}

func newClusterDiagnoseMediaIndexesCmd() *cobra.Command {
	var service string
	var rebuild, verifyDurations bool
	var limit int32
	cmd := &cobra.Command{
		Use:   "media-indexes",
		Short: "Find stored videos whose index (.dtsh) MistServer no longer accepts, and rebuild them",
		Long: `Find the stored clips and VODs of every cell whose index (.dtsh) is older than
the cell's MistServers require, or of unknown version.

A MistServer release can require a newer index. It then rebuilds an outdated
one when the video is first played, by reading the video again. Each cell also
rebuilds them in the background, newest first and a few at a time, for videos
on an edge and videos only in storage, and stores the result.

By default the command only reads. --rebuild also starts rebuilds right away,
within the limits of the background rebuild: run it again to start more. The
current index stays in use until its replacement is stored. The required
versions come from the MistServers themselves, through connected edges.

--verify-durations reads up to --limit stored indexes of each cell and lists
those that do not describe their media: the longest track ends more than two
seconds (or one percent) away from the catalog duration, or the object is no
valid index. Each cell also reads its stored indexes in the background and
logs every such index. Rebuild one with "frameworks asset reindex <id> --force".
Requires a platform-operator login.`,
		Example: `  frameworks cluster diagnose media-indexes
  frameworks cluster diagnose media-indexes --service foghorn-us --limit 500 --output json
  frameworks cluster diagnose media-indexes --rebuild
  frameworks cluster diagnose media-indexes --verify-durations --limit 1000`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if limit < 1 || limit > 1000 {
				return errors.New("--limit must be between 1 and 1000")
			}
			target := "list"
			if rebuild {
				target = "rebuild"
			} else if verifyDurations {
				target = "verify-durations"
			}
			if err := recordDiagnosticRead(cmd.Context(), "media-index", target, service); err != nil {
				return err
			}
			ctxCfg, err := activeContextWithAuth(cmd.Context())
			if err != nil {
				return err
			}
			live := &liveDVRDiagnosisSource{ctxCfg: ctxCfg, resolver: controlplane.NewResolver(ctxCfg)}
			defer live.resolver.Close()
			req := &foghornpb.DiagnoseMediaIndexesRequest{Rebuild: rebuild, Limit: limit, VerifyDurations: verifyDurations}
			return runMediaIndexDiagnose(cmd.Context(), cmd.OutOrStdout(), live, ctxCfg.Auth.JWT, service, req, output == "json")
		},
	}
	cmd.Flags().StringVar(&service, "service", "", "only this manifest Foghorn service entry (e.g. foghorn-eu)")
	cmd.Flags().BoolVar(&rebuild, "rebuild", false, "start rebuilds of outdated indexes, within the background limits")
	cmd.Flags().Int32Var(&limit, "limit", 100, "most videos to list per cell")
	cmd.Flags().BoolVar(&verifyDurations, "verify-durations", false, "read stored indexes and list those whose tracks do not end at their media's duration")
	return cmd
}

func (s *liveDVRDiagnosisSource) DiagnoseMediaIndexes(ctx context.Context, entry string, req *foghornpb.DiagnoseMediaIndexesRequest) (*foghornpb.DiagnoseMediaIndexesResponse, error) {
	fh, err := s.foghornClient(ctx, entry)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	return fh.DiagnoseMediaIndexes(ctx, req)
}

// mediaIndexCell is one cell's answer, or why there is none.
type mediaIndexCell struct {
	FoghornService string          `json:"foghorn_service"`
	Diagnosis      json.RawMessage `json:"diagnosis,omitempty"`
	Error          string          `json:"error,omitempty"`

	response *foghornpb.DiagnoseMediaIndexesResponse
}

func runMediaIndexDiagnose(ctx context.Context, w io.Writer, src mediaIndexDiagnosisSource, jwt, service string, req *foghornpb.DiagnoseMediaIndexesRequest, outputJSON bool) error {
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
	cells := make([]mediaIndexCell, 0, len(entries))
	failed := 0
	for _, entry := range entries {
		cell := mediaIndexCell{FoghornService: foghornEntryLabel(entry)}
		dctx, cancel := adminRPCContextTimeout(ctx, jwt, time.Minute)
		cell.response, err = src.DiagnoseMediaIndexes(fhclient.WithOperatorBearer(dctx, jwt), entry, req)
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
			renderMediaIndexCell(w, cell, req)
		}
	}
	if failed > 0 {
		return fmt.Errorf("media index diagnosis failed on %d of %d Foghorn entries", failed, len(entries))
	}
	return nil
}

// mediaIndexFoghornEntries lists the enabled Foghorn entries, or only the named one.
func mediaIndexFoghornEntries(manifest *inventory.Manifest, service string) ([]string, error) {
	if manifest == nil {
		return []string{service}, nil
	}
	var entries []string
	for name, svc := range manifest.Services {
		if svc.Enabled && serviceDeployMatches(name, svc, "foghorn") {
			entries = append(entries, name)
		}
	}
	slices.Sort(entries)
	switch {
	case service != "" && !slices.Contains(entries, service):
		return nil, fmt.Errorf("--service %q is not an enabled Foghorn entry in the manifest (entries: %s)", service, strings.Join(entries, ", "))
	case service != "":
		return []string{service}, nil
	case len(entries) == 0:
		return nil, errors.New("the manifest has no enabled Foghorn entry")
	}
	return entries, nil
}

func renderMediaIndexCell(w io.Writer, cell mediaIndexCell, req *foghornpb.DiagnoseMediaIndexesRequest) {
	_, _ = fmt.Fprintf(w, "\n%s\n", cell.FoghornService)
	if cell.Error != "" {
		_, _ = fmt.Fprintf(w, "  failed: %s\n", cell.Error)
		return
	}
	d := cell.response
	if req.GetVerifyDurations() {
		_, _ = fmt.Fprintf(w, "  %d stored indexes read, %d do not describe their media\n", d.GetVerified(), len(d.GetMismatched()))
		for _, m := range d.GetMismatched() {
			_, _ = fmt.Fprintf(w, "  - %s %s tenant=%s index_end=%dms catalog=%dms: %s\n", m.GetArtifactType(), m.GetArtifactHash(), m.GetTenantId(),
				m.GetIndexEndMs(), m.GetCatalogDurationMs(), m.GetReason())
		}
	}
	if len(d.GetRequirements()) == 0 {
		_, _ = fmt.Fprintln(w, "  unknown: no connected processing edge has reported the index versions its MistServer requires,")
		_, _ = fmt.Fprintln(w, "  so nothing was checked. Update the edges, then run this again.")
		return
	}
	for _, r := range d.GetRequirements() {
		_, _ = fmt.Fprintf(w, "  %s: version %d required", r.GetFormat(), r.GetVersion())
		for _, c := range d.GetCounts() {
			if c.GetFormat() == r.GetFormat() {
				_, _ = fmt.Fprintf(w, "; %d current, %d outdated, %d unknown, %d being rebuilt", c.GetCurrent(), c.GetOutdated(), c.GetUnknown(), c.GetRebuilding())
			}
		}
		_, _ = fmt.Fprintln(w)
	}
	if req.GetRebuild() {
		_, _ = fmt.Fprintf(w, "  started %d rebuilds\n", d.GetQueued())
	}
	if len(d.GetOutdated()) == 0 {
		_, _ = fmt.Fprintln(w, "  every checked index is current")
		return
	}
	_, _ = fmt.Fprintf(w, "  outdated or unknown (%d listed)\n", len(d.GetOutdated()))
	for _, o := range d.GetOutdated() {
		version := "unknown"
		if o.Version != nil {
			version = fmt.Sprint(o.GetVersion())
		}
		_, _ = fmt.Fprintf(w, "  - %s %s tenant=%s %s version=%s required=%d size=%d", o.GetArtifactType(), o.GetArtifactHash(), o.GetTenantId(), o.GetFormat(), version, o.GetRequiredVersion(), o.GetSizeBytes())
		if o.GetJobStatus() != "" {
			_, _ = fmt.Fprintf(w, " last_rebuild=%s", o.GetJobStatus())
		}
		if o.GetLastError() != "" {
			_, _ = fmt.Fprintf(w, " error=%q", o.GetLastError())
		}
		_, _ = fmt.Fprintln(w)
	}
}
