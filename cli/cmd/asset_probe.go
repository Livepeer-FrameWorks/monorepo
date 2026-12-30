package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/internal/controlplane"
	"frameworks/cli/pkg/assetprobe"

	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	controlpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type assetProbeReport struct {
	PlaybackID      string            `json:"playback_id"`
	ArtifactHash    string            `json:"artifact_hash,omitempty"`
	Edge            string            `json:"edge,omitempty"`
	Cluster         string            `json:"cluster,omitempty"`
	DurationSeconds float64           `json:"catalog_duration_seconds,omitempty"`
	Versions        map[string]string `json:"edge_versions,omitempty"`
	VersionError    string            `json:"edge_versions_error,omitempty"`
	// OperatorViewerGrant reports that the playback policy refused the probe
	// and it played the asset with an operator viewer grant.
	OperatorViewerGrant bool              `json:"operator_viewer_grant,omitempty"`
	FirstFailure        string            `json:"first_failure,omitempty"`
	Steps               []assetprobe.Step `json:"steps"`
}

type assetProbeFlags struct {
	edge, service, tokenFile, origin string
}

func newAssetProbeCmd() *cobra.Command {
	var flags assetProbeFlags
	cmd := &cobra.Command{
		Use:   "probe <playback-id>",
		Short: "Check stream info, HLS, and progressive MP4 on the viewer path",
		Long: `Resolve a saved asset through the normal viewer route, then sample HLS and MP4 at the start, middle, and end.
MP4 checks HTTP byte ranges and the timestamps in the returned media. Requires ffprobe and a platform-operator login.
For protected playback, pass an existing viewer JWT in --viewer-token-file and the allowed page origin if needed.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAssetProbeCommand(cmd, strings.TrimSpace(args[0]), flags)
		},
	}
	cmd.Flags().StringVar(&flags.edge, "edge", "", "select a node from the viewer routing response")
	cmd.Flags().StringVar(&flags.service, "service", "", "manifest Foghorn entry for reported edge versions")
	cmd.Flags().StringVar(&flags.tokenFile, "viewer-token-file", "", "read an existing viewer JWT from this file for protected assets")
	cmd.Flags().StringVar(&flags.origin, "origin", "", "viewer page origin for the asset's playback policy")
	return cmd
}

func runAssetProbeCommand(cmd *cobra.Command, playbackID string, flags assetProbeFlags) error {
	opts, err := validateAssetProbeInput(playbackID, flags)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	cm, cfg, cleanup, err := operatorJWTCommodoreClient(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	defer cm.Close()
	lookupCtx, cancel := adminRPCContext(ctx, cfg.Auth.JWT)
	defer cancel()
	if err = cm.AdminRecordDiagnosticRead(lookupCtx, &commodorepb.AdminRecordDiagnosticReadRequest{
		Kind: "asset-probe", TargetId: playbackID, Service: flags.service,
	}); err != nil {
		return diagnosticAccessError("asset-probe", err)
	}
	report := assetProbeReport{PlaybackID: playbackID}
	identity, err := cm.AdminResolveAsset(lookupCtx, &commodorepb.AdminResolveAssetRequest{Identifier: playbackID})
	if err != nil {
		return fmt.Errorf("resolve asset in Commodore: %w", err)
	}
	if !strings.EqualFold(identity.GetPlaybackId(), playbackID) {
		return errors.New("asset probe requires the playback ID")
	}
	report.ArtifactHash = identity.GetArtifactHash()
	resolver := controlplane.NewResolver(cfg)
	defer resolver.Close()
	// The stored file is checked from storage on every path, so a recording
	// that viewer routing refuses to an operator is still verified.
	storedStep := func(catalogSeconds float64) assetprobe.Step {
		storedCtx, stop := context.WithTimeout(ctx, 2*time.Minute)
		defer stop()
		return assetProbeStoredMedia(storedCtx, resolver, cfg, identity, flags.service, opts.FFprobe, catalogSeconds)
	}
	// This JWT authenticates the internal Commodore call. Viewer placement
	// still checks the separate viewer token and origin in the request.
	viewerCtx, finish := adminRPCContextTimeout(ctx, cfg.Auth.JWT, 25*time.Second)
	defer finish()
	req := &sharedpb.ViewerEndpointRequest{ContentId: identity.GetPlaybackId()}
	if opts.ViewerToken != "" {
		req.ViewerToken = &opts.ViewerToken
	}
	if opts.Origin != "" {
		req.ViewerOrigin = &opts.Origin
	}
	viewerResponse, err := resolveAssetProbeViewer(req, &opts, &report,
		func(req *sharedpb.ViewerEndpointRequest) (*sharedpb.ViewerEndpointResponse, error) {
			return cm.ResolveViewer(viewerCtx, req)
		},
		func() (string, error) { return assetProbeViewerGrant(ctx, resolver, cfg, identity, flags.service) })
	if err != nil {
		return writeAssetProbeFailure(cmd, report, "viewer routing", err, storedStep(0))
	}
	endpoint, err := assetprobe.SelectEndpoint(viewerResponse, strings.TrimSpace(flags.edge))
	if err != nil {
		return writeAssetProbeFailure(cmd, report, "viewer routing", err, storedStep(float64(viewerResponse.GetMetadata().GetDurationSeconds())))
	}
	report.Edge = endpoint.GetNodeId()
	report.Cluster = endpoint.GetClusterId()
	if report.Cluster == "" {
		report.Cluster = identity.GetOriginClusterId()
	}
	metadata := viewerResponse.GetMetadata()
	if metadata.GetIsLive() {
		return writeAssetProbeFailure(cmd, report, "viewer routing", errors.New("asset is still live"))
	}
	opts.PlaybackID = identity.GetPlaybackId()
	opts.DurationSeconds = float64(metadata.GetDurationSeconds())
	report.DurationSeconds = opts.DurationSeconds
	report.Versions, report.VersionError = assetProbeVersions(ctx, resolver, report.Cluster, flags.service, cfg.Auth.JWT, report.Edge,
		func(ctx context.Context, entry string) (*fhclient.GRPCClient, error) {
			return diagnosticFoghornClient(ctx, resolver, cfg, entry)
		})
	if identity.GetChapterId() != "" && identity.GetDvrHash() != "" {
		// A seek into a gap of the recording lands at the media after it.
		if diagnosis, diagErr := assetProbeDVRDiagnosis(ctx, resolver, cfg, identity, flags.service); diagErr == nil {
			opts.Gaps = chapterGaps(diagnosis, identity.GetChapterId())
		}
	}
	probeCtx, stop := context.WithTimeout(ctx, 3*time.Minute)
	defer stop()
	report.Steps = append(assetprobe.Run(probeCtx, endpoint, opts), storedStep(opts.DurationSeconds))
	return writeAssetProbe(cmd.OutOrStdout(), report, output == "json")
}

// assetProbeStoredMedia checks the end of the stored file through a
// short-lived operator download grant. A DVR chapter is held to the part of
// its window the recording covers; other media to the catalog duration.
func assetProbeStoredMedia(ctx context.Context, resolver *controlplane.Resolver, cfg fwcfg.Context, identity *commodorepb.AdminResolveAssetResponse,
	service, ffprobe string, catalogSeconds float64,
) assetprobe.Step {
	const name = "stored media end"
	manifest, err := resolver.Manifest(ctx)
	if err != nil {
		return assetprobe.Step{Name: name, Error: err.Error()}
	}
	entry, err := foghornEntryForDVR(manifest, identity.GetOriginClusterId(), strings.TrimSpace(service))
	if err != nil {
		return assetprobe.Step{Name: name, Error: err.Error()}
	}
	client, err := diagnosticFoghornClient(ctx, resolver, cfg, entry)
	if err != nil {
		return assetprobe.Step{Name: name, Error: err.Error()}
	}
	defer client.Close()
	rpc, cancel := adminRPCContextTimeout(ctx, cfg.Auth.JWT, dvrDiagnoseRPCTimeout)
	defer cancel()
	expected := catalogSeconds
	chapter := identity.GetChapterId() != "" && identity.GetDvrHash() != ""
	leftOut := ""
	if chapter {
		diagnosis, diagErr := client.DiagnoseDVR(withOperatorBearer(rpc, cfg.Auth.JWT), identity.GetDvrHash())
		if diagErr != nil {
			return assetprobe.Step{Name: name, Error: fmt.Sprintf("read the chapter's recording: %v", diagErr)}
		}
		expected = chapterExpectedSeconds(diagnosis, identity.GetChapterId())
		leftOut = chapterLeftOutProblem(diagnosis, identity.GetChapterId())
	}
	inspected, err := client.InspectAsset(withOperatorBearer(rpc, cfg.Auth.JWT), &foghornpb.InspectAssetRequest{
		TenantId: identity.GetTenantId(), ArtifactHash: identity.GetArtifactHash(), ChapterId: identity.GetChapterId(),
	})
	if err != nil {
		return withLeftOutSegments(assetprobe.Step{Name: name, Error: fmt.Sprintf("read the asset's operator restore: %v", err)}, leftOut, nil)
	}
	restore := storedMediaRestore(inspected.GetOperatorRestore(), chapter, expected)
	grant, err := issueAssetShare(withOperatorBearer(rpc, cfg.Auth.JWT), assetShareCalls{
		record: recordDiagnosticAccess,
		share:  client.ShareAsset,
	}, identity, 15*time.Minute, "", service)
	if err != nil {
		return withLeftOutSegments(assetprobe.Step{Name: name, Error: fmt.Sprintf("issue a storage read grant: %v", err)}, leftOut, restore)
	}
	step := assetprobe.StoredMediaEnd(ctx, grant.GetDownloadUrl(), grant.GetSizeBytes(), expected, restore, ffprobe)
	return withLeftOutSegments(step, leftOut, restore)
}

// withLeftOutSegments adds the recorded segments a chapter lacks to the
// stored-media step, next to whatever the file check found. Without an
// operator restore they fail the step. With one the stored media is the
// restored file, and the repair's settle clears a chapter's left-out record
// only for the segments it compared, so the ones it did not are reported in
// the detail without failing a chapter the operator restored.
func withLeftOutSegments(step assetprobe.Step, leftOut string, restore *assetprobe.Restore) assetprobe.Step {
	if leftOut == "" {
		return step
	}
	if restore != nil && restore.RestoredSeconds > 0 {
		note := "the segment ledger does not confirm these under the operator restore: " + leftOut
		if step.Detail != "" {
			note = step.Detail + "; " + note
		}
		step.Detail = note
		return step
	}
	if step.Error != "" {
		step.Error += "; " + leftOut
	} else {
		step.Error = leftOut
	}
	return step
}

// storedMediaRestore is the operator restore in effect that stored media is
// held to, or nil without one. What the media covered before it is the
// recording's span of a chapter, otherwise the duration of the media the
// restore replaced.
func storedMediaRestore(r *foghornpb.InspectedRestore, chapter bool, chapterSpanSeconds float64) *assetprobe.Restore {
	if r == nil {
		return nil
	}
	restore := &assetprobe.Restore{
		CommittedAt: r.GetCommittedAt().AsTime(), OperatorID: r.GetOperatorId(),
		RestoredSeconds: float64(r.GetRestoredDurationMs()) / 1000, OriginalSeconds: float64(r.GetReplacedDurationMs()) / 1000,
	}
	if chapter {
		restore.OriginalSeconds = chapterSpanSeconds
	}
	return restore
}

// assetProbeDVRDiagnosis reads the recording a chapter belongs to.
func assetProbeDVRDiagnosis(ctx context.Context, resolver *controlplane.Resolver, cfg fwcfg.Context, identity *commodorepb.AdminResolveAssetResponse, service string) (*foghornpb.DiagnoseDVRResponse, error) {
	manifest, err := resolver.Manifest(ctx)
	if err != nil {
		return nil, err
	}
	entry, err := foghornEntryForDVR(manifest, identity.GetOriginClusterId(), strings.TrimSpace(service))
	if err != nil {
		return nil, err
	}
	client, err := diagnosticFoghornClient(ctx, resolver, cfg, entry)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	rpc, cancel := adminRPCContextTimeout(ctx, cfg.Auth.JWT, dvrDiagnoseRPCTimeout)
	defer cancel()
	return client.DiagnoseDVR(withOperatorBearer(rpc, cfg.Auth.JWT), identity.GetDvrHash())
}

// chapterGaps are the recording's segment gaps inside a chapter's window, in
// seconds from the chapter's first media.
func chapterGaps(diagnosis *foghornpb.DiagnoseDVRResponse, chapterID string) []assetprobe.Gap {
	first := diagnosis.GetSegments().GetFirstMediaStartMs()
	for _, chapter := range diagnosis.GetChapters() {
		if chapter.GetChapterId() != chapterID {
			continue
		}
		origin := max(chapter.GetStartMs(), first)
		if chapter.ActualMediaStartMs != nil {
			origin = chapter.GetActualMediaStartMs()
		}
		var gaps []assetprobe.Gap
		for _, gap := range diagnosis.GetSegments().GetGaps() {
			start, end := max(gap.GetStartMs(), chapter.GetStartMs()), min(gap.GetEndMs(), chapter.GetEndMs())
			if end > start {
				gaps = append(gaps, assetprobe.Gap{StartSeconds: float64(start-origin) / 1000, EndSeconds: float64(end-origin) / 1000})
			}
		}
		return gaps
	}
	return nil
}

// chapterExpectedSeconds is the length of the media a chapter holds: the media
// range its segments recorded, which can be shorter than its window when
// segments meet at its edges. Without that range it is the part of the window
// the recording's segments cover, or 0 when the diagnosis cannot tell.
func chapterExpectedSeconds(diagnosis *foghornpb.DiagnoseDVRResponse, chapterID string) float64 {
	first, last := diagnosis.GetSegments().GetFirstMediaStartMs(), diagnosis.GetSegments().GetLastMediaEndMs()
	for _, chapter := range diagnosis.GetChapters() {
		if chapter.GetChapterId() != chapterID {
			continue
		}
		if chapter.ActualMediaStartMs != nil && chapter.ActualMediaEndMs != nil && chapter.GetActualMediaEndMs() > chapter.GetActualMediaStartMs() {
			return float64(chapter.GetActualMediaEndMs()-chapter.GetActualMediaStartMs()) / 1000
		}
		if last <= first {
			return 0
		}
		start, end := max(chapter.GetStartMs(), first), min(chapter.GetEndMs(), last)
		if end <= start {
			return 0
		}
		return float64(end-start) / 1000
	}
	return 0
}

// chapterLeftOutProblem names the recorded segments a chapter's media lacks:
// segments of the recording's ledger that start inside its window but lie
// outside the media range its artifact holds. Its expected length is that
// actual range, so a chapter finalized without its last segments would match
// its own short file; these segments are what tell it from a chapter whose
// recording really was that short. Empty when it lacks none, or when the
// Foghorn predates the field.
func chapterLeftOutProblem(diagnosis *foghornpb.DiagnoseDVRResponse, chapterID string) string {
	const listed = 10
	for _, chapter := range diagnosis.GetChapters() {
		if chapter.GetChapterId() != chapterID {
			continue
		}
		left := chapter.GetLeftOutSegments()
		total := max(chapter.GetLeftOutCount(), int64(len(left)))
		if total == 0 {
			return ""
		}
		names := make([]string, 0, min(len(left), listed)+1)
		for _, seg := range left[:min(len(left), listed)] {
			names = append(names, fmt.Sprintf("sequence %d %s (%d-%d ms, %s)", seg.GetSequence(), seg.GetSegmentName(), seg.GetMediaStartMs(), seg.GetMediaEndMs(), seg.GetStatus()))
		}
		if shown := int64(len(names)); total > shown {
			names = append(names, fmt.Sprintf("and %d more", total-shown))
		}
		held := "no recorded media range"
		if chapter.ActualMediaStartMs != nil && chapter.ActualMediaEndMs != nil {
			held = fmt.Sprintf("media %d-%d ms", chapter.GetActualMediaStartMs(), chapter.GetActualMediaEndMs())
		}
		return fmt.Sprintf("chapter %s holds %s but lacks %d recorded segments inside its window %d-%d ms: %s",
			chapterID, held, total, chapter.GetStartMs(), chapter.GetEndMs(), strings.Join(names, ", "))
	}
	return ""
}

func validateAssetProbeInput(playbackID string, flags assetProbeFlags) (assetprobe.Options, error) {
	var opts assetprobe.Options
	if playbackID == "" || len(playbackID) > 32 || strings.ContainsAny(playbackID, "/\\?#%") ||
		strings.ContainsFunc(playbackID, unicode.IsSpace) || strings.ContainsFunc(playbackID, unicode.IsControl) {
		return opts, errors.New("invalid playback ID")
	}
	if flags.origin != "" {
		u, err := url.Parse(flags.origin)
		if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery || (u.Scheme != "http" && u.Scheme != "https") {
			return opts, errors.New("--origin must be an HTTP origin without a path")
		}
		opts.Origin = flags.origin
	}
	if flags.tokenFile != "" {
		file, err := os.Open(flags.tokenFile)
		if err != nil {
			return opts, fmt.Errorf("open viewer token file: %w", err)
		}
		defer file.Close()
		const maxViewerToken = 16 << 10
		body, err := io.ReadAll(io.LimitReader(file, maxViewerToken+1))
		if err != nil || len(body) > maxViewerToken {
			return opts, errors.New("could not read a viewer token of at most 16 KiB")
		}
		opts.ViewerToken = strings.TrimSpace(string(body))
		if opts.ViewerToken == "" || strings.ContainsFunc(opts.ViewerToken, unicode.IsSpace) {
			return opts, errors.New("viewer token file must contain one JWT")
		}
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		return opts, errors.New("ffprobe is required to verify media timestamps")
	}
	opts.FFprobe = ffprobe
	return opts, nil
}

func assetProbeVersions(ctx context.Context, resolver *controlplane.Resolver, cluster, service, jwt, node string,
	dial func(context.Context, string) (*fhclient.GRPCClient, error),
) (map[string]string, string) {
	ctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	manifest, err := resolver.Manifest(ctx)
	if err != nil {
		return nil, err.Error()
	}
	entry, err := foghornEntryForDVR(manifest, cluster, strings.TrimSpace(service))
	if err != nil {
		return nil, err.Error()
	}
	client, err := dial(ctx, entry)
	if err != nil {
		return nil, err.Error()
	}
	defer client.Close()
	health, _, err := client.GetNodeHealth(withOperatorBearer(ctx, jwt), &controlpb.GetNodeHealthRequest{NodeId: node})
	if err != nil {
		return nil, err.Error()
	}
	versions := make(map[string]string)
	for _, component := range health.GetComponentVersions() {
		if component.GetComponent() != "" && component.GetVersion() != "" {
			versions[component.GetComponent()] = component.GetVersion()
		}
	}
	if len(versions) == 0 {
		return nil, "the edge did not report component versions"
	}
	return versions, ""
}

func writeAssetProbeFailure(cmd *cobra.Command, report assetProbeReport, stage string, err error, more ...assetprobe.Step) error {
	report.Steps = append([]assetprobe.Step{{Name: stage, Error: err.Error()}}, more...)
	return writeAssetProbe(cmd.OutOrStdout(), report, output == "json")
}

func writeAssetProbe(w io.Writer, report assetProbeReport, asJSON bool) error {
	for _, step := range report.Steps {
		if step.Error != "" {
			report.FirstFailure = step.Name
			break
		}
	}
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else if err := writeAssetProbeText(w, report); err != nil {
		return err
	}
	if report.FirstFailure != "" {
		return fmt.Errorf("playback probe failed at %s", report.FirstFailure)
	}
	return nil
}

func writeAssetProbeText(w io.Writer, report assetProbeReport) error {
	var body strings.Builder
	fmt.Fprintf(&body, "Playback %s  Edge %s  Cluster %s\n", report.PlaybackID, dashIfEmpty(report.Edge), dashIfEmpty(report.Cluster))
	if report.OperatorViewerGrant {
		fmt.Fprintln(&body, "  Played with an operator viewer grant: the playback policy refused the probe without a viewer token")
	}
	if report.VersionError != "" {
		fmt.Fprintf(&body, "  Edge versions unavailable (%s)\n", report.VersionError)
	}
	if len(report.Versions) != 0 {
		versions, err := json.Marshal(report.Versions)
		if err != nil {
			return err
		}
		fmt.Fprintf(&body, "  Versions %s\n", versions)
	}
	for _, step := range report.Steps {
		result := "PASS"
		if step.Error != "" {
			result = "FAIL"
		}
		fmt.Fprintf(&body, "  %s  %s", result, step.Name)
		if step.RequestedSeconds != nil {
			fmt.Fprintf(&body, "  requested %.2fs", *step.RequestedSeconds)
		}
		if step.ObservedSeconds != nil {
			fmt.Fprintf(&body, "  observed %.2fs", *step.ObservedSeconds)
		}
		if step.Detail != "" {
			fmt.Fprintf(&body, "  %s", step.Detail)
		}
		if step.Error != "" {
			fmt.Fprintf(&body, "  %s", step.Error)
		}
		body.WriteByte('\n')
	}
	_, err := io.WriteString(w, body.String())
	return err
}

// assetProbeViewerError reports a failed viewer resolution by its status code
// alone: the message can carry edge URLs and customer-supplied policy text.
// PermissionDenied is the content's playback policy refusing a viewer, such as
// signed playback without a token.
// resolveAssetProbeViewer resolves the viewer route. When the playback policy
// refuses an operator who passed no viewer token, it plays the asset with an
// operator viewer grant for it instead and records that in the report.
func resolveAssetProbeViewer(req *sharedpb.ViewerEndpointRequest, opts *assetprobe.Options, report *assetProbeReport,
	resolve func(*sharedpb.ViewerEndpointRequest) (*sharedpb.ViewerEndpointResponse, error), grant func() (string, error),
) (*sharedpb.ViewerEndpointResponse, error) {
	response, err := resolve(req)
	if status.Code(err) == codes.PermissionDenied && opts.ViewerToken == "" {
		token, grantErr := grant()
		if grantErr != nil {
			return nil, fmt.Errorf("%w; issuing an operator viewer grant failed (%s)", assetProbeViewerError(err), status.Code(grantErr))
		}
		opts.ViewerToken = token
		report.OperatorViewerGrant = true
		req.ViewerToken = &opts.ViewerToken
		response, err = resolve(req)
	}
	if err != nil {
		// Viewer errors can include edge URLs and customer-supplied policy errors.
		return nil, assetProbeViewerError(err)
	}
	return response, nil
}

// assetProbeViewerGrant asks the asset's Foghorn for an operator viewer grant
// for this asset alone; Foghorn logs who received it.
var assetProbeViewerGrant = func(ctx context.Context, resolver *controlplane.Resolver, cfg fwcfg.Context, identity *commodorepb.AdminResolveAssetResponse, service string) (string, error) {
	manifest, err := resolver.Manifest(ctx)
	if err != nil {
		return "", err
	}
	entry, err := foghornEntryForDVR(manifest, identity.GetOriginClusterId(), strings.TrimSpace(service))
	if err != nil {
		return "", err
	}
	client, err := diagnosticFoghornClient(ctx, resolver, cfg, entry)
	if err != nil {
		return "", err
	}
	defer client.Close()
	grant, err := client.IssueOperatorViewerGrant(withOperatorBearer(ctx, cfg.Auth.JWT), &foghornpb.IssueOperatorViewerGrantRequest{
		TenantId: identity.GetTenantId(), ArtifactHash: identity.GetArtifactHash(),
	})
	if err != nil {
		return "", err
	}
	return grant.GetToken(), nil
}

func assetProbeViewerError(err error) error {
	code := status.Code(err)
	if code == codes.PermissionDenied {
		return fmt.Errorf("viewer resolution failed (%s): the content's playback policy refused the probe; pass a viewer token with --viewer-token-file, and --origin if the policy limits origins", code)
	}
	return fmt.Errorf("viewer resolution failed (%s)", code)
}
