package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	"frameworks/cli/internal/controlplane"
	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/inventory"
	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type playbackDiagnosisSource interface {
	ResolveStream(context.Context, string) (*commodorepb.DiagnoseStreamResponse, error)
	Manifest(context.Context) (*inventory.Manifest, error)
	DiagnosePlayback(context.Context, string, *foghornpb.DiagnosePlaybackRequest) (*foghornpb.DiagnosePlaybackResponse, error)
}

func newClusterDiagnosePlaybackCmd() *cobra.Command {
	var service, stream, asset string
	var since time.Duration
	var qoe bool
	cmd := &cobra.Command{Use: "playback", Short: "Show Foghorn's viewer refusals, denials, use-grant and unavailable answers by stream, edge and reason", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if qoe {
				if service != "" {
					return fmt.Errorf("--service selects a Foghorn entry and cannot be used with --qoe")
				}
				return runPlaybackQoe(cmd.Context(), cmd.OutOrStdout(), strings.TrimSpace(stream), strings.TrimSpace(asset), since, output == "json")
			}
			if asset != "" {
				return fmt.Errorf("--asset requires --qoe")
			}
			target := strings.TrimSpace(stream)
			if target == "" {
				target = "all"
			}
			if err := recordDiagnosticRead(cmd.Context(), "playback", target, service); err != nil {
				return err
			}
			cfg, err := activeContextWithAuth(cmd.Context())
			if err != nil {
				return err
			}
			resolver := controlplane.NewResolver(cfg)
			defer resolver.Close()
			c, _, cleanup, err := commodoreGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer c.Close()
			src := &liveStreamDiagnosisSource{liveDVRDiagnosisSource: &liveDVRDiagnosisSource{ctxCfg: cfg, resolver: resolver}, resolve: c.DiagnoseStream}
			return runPlaybackDiagnose(cmd.Context(), cmd.OutOrStdout(), src, cfg.Auth.JWT, strings.TrimSpace(stream), since, service, output == "json")
		}}
	cmd.Flags().StringVar(&stream, "stream", "", "stream ID or playback ID (default: every stream)")
	cmd.Flags().StringVar(&asset, "asset", "", "playback ID, chapter ID, or artifact hash for --qoe")
	cmd.Flags().BoolVar(&qoe, "qoe", false, "report opt-in player sessions for one stream or asset")
	cmd.Flags().DurationVar(&since, "since", time.Hour, "how far back to count (Foghorn keeps 24h, in memory, since its last start)")
	cmd.Flags().StringVar(&service, "service", "", "manifest Foghorn service entry to query (default: every cell)")
	return cmd
}

func (s *liveStreamDiagnosisSource) DiagnosePlayback(ctx context.Context, entry string, req *foghornpb.DiagnosePlaybackRequest) (*foghornpb.DiagnosePlaybackResponse, error) {
	fh, err := s.foghornClient(ctx, entry)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	return fh.DiagnosePlayback(ctx, req)
}

type playbackCellDiagnosis struct {
	Service   string          `json:"service"`
	Diagnosis json.RawMessage `json:"diagnosis,omitempty"`
	Error     string          `json:"error,omitempty"`
	runtime   *foghornpb.DiagnosePlaybackResponse
}

// foghornEntries lists every enabled Foghorn entry of the manifest.
func foghornEntries(manifest *inventory.Manifest) []string {
	var entries []string
	if manifest == nil {
		return nil
	}
	for name, svc := range manifest.Services {
		if svc.Enabled && serviceDeployMatches(name, svc, "foghorn") {
			entries = append(entries, name)
		}
	}
	sort.Strings(entries)
	return entries
}

func runPlaybackDiagnose(ctx context.Context, w io.Writer, src playbackDiagnosisSource, jwt, stream string, since time.Duration, service string, jsonOutput bool) error {
	if err := requireOperatorSession(jwt); err != nil {
		return err
	}
	if since <= 0 {
		return fmt.Errorf("--since must be positive")
	}
	lookupCtx, cancel := adminRPCContextTimeout(ctx, jwt, dvrDiagnoseRPCTimeout)
	defer cancel()
	var names []string
	if stream != "" {
		resolved, err := src.ResolveStream(lookupCtx, stream)
		if err != nil {
			return fmt.Errorf("resolve stream: %w", err)
		}
		for _, name := range []string{resolved.GetInternalName(), resolved.GetPlaybackId()} {
			if name != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	manifest, err := src.Manifest(lookupCtx)
	if err != nil {
		return err
	}
	entries := foghornEntries(manifest)
	if manifest == nil && service == "" {
		// A local-access context: its own Foghorn endpoint.
		entries = []string{""}
	}
	if service != "" {
		entry, entryErr := foghornEntryForDVR(manifest, "", service)
		if entryErr != nil {
			return entryErr
		}
		entries = []string{entry}
	}
	if len(entries) == 0 {
		return fmt.Errorf("no enabled Foghorn entry in the manifest")
	}
	from := time.Now().Add(-since)
	req := &foghornpb.DiagnosePlaybackRequest{StreamNames: names, Since: timestamppb.New(from)}
	var cells []playbackCellDiagnosis
	incomplete := false
	for _, entry := range entries {
		item := playbackCellDiagnosis{Service: entry}
		cellCtx, cancelCell := adminRPCContextTimeout(ctx, jwt, dvrDiagnoseRPCTimeout)
		runtime, callErr := src.DiagnosePlayback(fhclient.WithOperatorBearer(cellCtx, jwt), entry, req)
		cancelCell()
		if callErr == nil {
			item.runtime = runtime
			item.Diagnosis, callErr = protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(runtime)
			if len(runtime.GetReplicaErrors()) > 0 {
				incomplete = true
			}
		}
		if callErr != nil {
			item.Error = callErr.Error()
			incomplete = true
		}
		cells = append(cells, item)
	}
	if jsonOutput {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(struct {
			StreamNames []string                `json:"stream_names"`
			Since       string                  `json:"since"`
			Cells       []playbackCellDiagnosis `json:"cells"`
		}{names, from.UTC().Format(time.RFC3339), cells}); err != nil {
			return err
		}
	} else {
		title := "Playback answers, every stream"
		if stream != "" {
			title = "Playback answers for " + strings.Join(names, " / ")
		}
		ux.Heading(w, title)
		fmt.Fprintf(w, "  since %s (counts are in memory per Foghorn replica, kept 24h, reset when a replica restarts)\n", from.UTC().Format(time.RFC3339))
		for _, cell := range cells {
			fmt.Fprintf(w, "\nCell %s:\n", foghornEntryLabel(cell.Service))
			if cell.Error != "" {
				fmt.Fprintf(w, "  unavailable: %s\n", cell.Error)
				continue
			}
			r := cell.runtime
			fmt.Fprintf(w, "  replicas read: %s\n", strings.Join(r.GetReplicas(), ", "))
			for _, e := range r.GetReplicaErrors() {
				fmt.Fprintf(w, "  replica %s not read: %s\n", e.GetReplica(), e.GetError())
			}
			if r.GetDropped() > 0 {
				fmt.Fprintf(w, "  %d answers not counted: a replica's series limit was reached\n", r.GetDropped())
			}
			printPlaybackCounts(w, r.GetCounts())
		}
	}
	if incomplete {
		return fmt.Errorf("playback diagnosis incomplete; one or more cells or replicas could not be read")
	}
	return nil
}

// printPlaybackCounts writes one line per stream, edge, kind, reason and key
// ID, summed over replicas.
func printPlaybackCounts(w io.Writer, counts []*foghornpb.PlaybackOutcomeCount) {
	type key struct{ stream, node, kind, reason, kid string }
	sums := map[key]int64{}
	last := map[key]time.Time{}
	for _, c := range counts {
		k := key{c.GetStream(), c.GetNodeId(), c.GetKind(), c.GetReason(), c.GetKid()}
		sums[k] += c.GetCount()
		if at := c.GetLast().AsTime(); c.GetLast() != nil && at.After(last[k]) {
			last[k] = at
		}
	}
	if len(sums) == 0 {
		fmt.Fprintln(w, "  no refusals, denials, use-grant or unavailable answers")
		return
	}
	keys := make([]key, 0, len(sums))
	for k := range sums {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b key) int {
		return strings.Compare(a.stream+"\x00"+a.node+"\x00"+a.kind+"\x00"+a.reason+"\x00"+a.kid, b.stream+"\x00"+b.node+"\x00"+b.kind+"\x00"+b.reason+"\x00"+b.kid)
	})
	for _, k := range keys {
		kid := ""
		if k.kid != "" {
			kid = " kid=" + k.kid
		}
		lastAt := "-"
		if !last[k].IsZero() {
			lastAt = last[k].UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(w, "  stream=%s edge=%s %s reason=%s%s count=%d last=%s\n", k.stream, dashIfEmpty(k.node), k.kind, dashIfEmpty(k.reason), kid, sums[k], lastAt)
	}
}
