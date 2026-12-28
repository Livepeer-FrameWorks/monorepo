package cmd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/internal/controlplane"
	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/remoteaccess"
	"frameworks/cli/pkg/watchdog"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
	fwversion "github.com/Livepeer-FrameWorks/monorepo/pkg/version"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	edgeReleaseSyncRPCTimeout = 60 * time.Second
	// edgeReleaseSyncStallWindow bounds the edge release target sync by silence: the manifest fetch, the release
	// publish and each cluster's target are progress, so a manifest with many clusters runs as long as each one is set.
	// It covers the longest silent step, one cluster's retried SetClusterReleaseTarget.
	edgeReleaseSyncStallWindow = 10 * time.Minute
	edgeReleaseSyncAttempts    = 6
	edgeReleaseSyncBaseDelay   = 250 * time.Millisecond
)

// edgeReleaseQMClient is the narrow Quartermaster surface the release-target
// handlers call. *qmclient.GRPCClient satisfies it; tests inject a fake so the
// call+render logic is exercised without a live control plane.
type edgeReleaseQMClient interface {
	ListEdgeReleases(ctx context.Context, req *quartermasterpb.ListEdgeReleasesRequest) (*quartermasterpb.ListEdgeReleasesResponse, error)
	GetClusterReleaseTarget(ctx context.Context, req *quartermasterpb.GetClusterReleaseTargetRequest) (*quartermasterpb.ClusterReleaseTargetResponse, error)
	SetClusterReleaseTarget(ctx context.Context, req *quartermasterpb.SetClusterReleaseTargetRequest) (*quartermasterpb.ClusterReleaseTargetResponse, error)
}

func newClusterReleasesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "releases",
		Short: "Manage edge release catalog and cluster rollout targets",
	}
	cmd.AddCommand(newClusterReleasesListCmd())
	cmd.AddCommand(newClusterReleasesPublishCmd())
	cmd.AddCommand(newClusterReleaseTargetCmd())
	return cmd
}

func newClusterReleasesPublishCmd() *cobra.Command {
	var version string
	var remoteOS string
	var remoteArch string
	cmd := &cobra.Command{
		Use:   "publish --version <version>",
		Short: "Repair or backfill a GitOps edge release row in Quartermaster",
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(version) == "" {
				return fmt.Errorf("--version is required")
			}
			qm, ctxCfg, releaseRepos, cleanup, err := edgeReleaseQMClientForCommand(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			defer func() { _ = qm.Close() }()
			channel, resolved := gitops.ResolveVersion(version)
			resp, err := publishEdgeReleaseFromGitOpsResolvedRepos(cmd, qm, ctxCfg, releaseRepos, channel, resolved, remoteOS, remoteArch)
			if err != nil {
				return err
			}
			release := resp.GetRelease()
			ux.Result(cmd.OutOrStdout(), []ux.ResultField{{
				Key:    "edge-release",
				OK:     true,
				Detail: fmt.Sprintf("%s/%s", release.GetChannel(), release.GetVersion()),
			}})
			return nil
		},
	}
	cmd.Flags().StringVar(&version, "version", "", "GitOps release version or channel")
	cmd.Flags().StringVar(&remoteOS, "os", "", "optional artifact operating system filter")
	cmd.Flags().StringVar(&remoteArch, "arch", "", "optional artifact architecture filter")
	return cmd
}

func newClusterReleasesListCmd() *cobra.Command {
	var channel string
	var version string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List edge releases",
		RunE: func(cmd *cobra.Command, args []string) error {
			qm, ctxCfg, cleanup, err := clusterNodesQMClient(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			defer func() { _ = qm.Close() }()
			cctx, cancel := clusterNodesRPCContext(cmd.Context(), ctxCfg, 15*time.Second)
			defer cancel()
			return runReleasesList(cctx, cmd.OutOrStdout(), qm, channel, version)
		},
	}
	cmd.Flags().StringVar(&channel, "channel", "", "release channel filter")
	cmd.Flags().StringVar(&version, "version", "", "release version filter")
	return cmd
}

// runReleasesList queries the edge-release catalog and renders one line per
// release (or a "none found" notice). Seam-extracted from the list handler so
// the render contract is unit-tested with a fake Quartermaster client.
func runReleasesList(ctx context.Context, w io.Writer, qm edgeReleaseQMClient, channel, version string) error {
	resp, err := qm.ListEdgeReleases(ctx, &quartermasterpb.ListEdgeReleasesRequest{
		Channel: strings.TrimSpace(channel),
		Version: strings.TrimSpace(version),
	})
	if err != nil {
		return err
	}
	if len(resp.GetReleases()) == 0 {
		fmt.Fprintln(w, "No edge releases found.")
		return nil
	}
	for _, release := range resp.GetReleases() {
		if release == nil {
			continue
		}
		when := "-"
		if release.GetPublishedAt() != nil {
			when = release.GetPublishedAt().AsTime().Format(time.RFC3339)
		}
		_, _ = fmt.Fprintf(w, " - %s/%s published=%s components=%s\n", release.GetChannel(), release.GetVersion(), when, release.GetComponentsJson())
	}
	return nil
}

func newClusterReleaseTargetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "target",
		Short: "Inspect or override a cluster edge release target",
	}
	cmd.AddCommand(newClusterReleaseTargetSetCmd())
	cmd.AddCommand(newClusterReleaseTargetSyncCmd())
	cmd.AddCommand(newClusterReleaseTargetGetCmd())
	cmd.AddCommand(newClusterReleaseTargetListCmd())
	cmd.AddCommand(newClusterReleaseTargetPauseCmd())
	cmd.AddCommand(newClusterReleaseTargetUnpauseCmd())
	return cmd
}

func newClusterReleaseTargetSyncCmd() *cobra.Command {
	var version string
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync cluster edge release targets from the GitOps manifest",
		Long: `Publish the selected release and point every manifest cluster's edge release
target at it. Existing targets keep their pause; new targets are unpaused.
Unpaused targets update their edges automatically after the release moves.

Publishing can also start updates of unpaused targets outside the manifest. Find
them with 'cluster releases target list' first. Do not use 'cluster releases
target set' to unpause a target during a rollout.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			rc, err := resolveClusterManifest(cmd)
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			selector := strings.TrimSpace(version)
			if selector == "" {
				selector = rc.Manifest.ResolvedChannel()
			}
			return syncClusterEdgeReleaseTargetFromGitOps(cmd, rc, selector, nil)
		},
	}
	cmd.Flags().StringVar(&version, "version", "", "GitOps release version or channel (defaults to manifest channel)")
	return cmd
}

func newClusterReleaseTargetSetCmd() *cobra.Command {
	var clusterID string
	var channel string
	var version string
	var paused bool
	var rolloutPlan string
	cmd := &cobra.Command{
		Use:   "set",
		Short: "Override a cluster edge release target",
		Long: `Replace a cluster's whole edge release target, whatever is stored. This can
overwrite a newer change by another operator or command, and it does not warn.

Without --paused the target is unpaused. Without --rollout-plan its plan becomes
{}. Without --version it follows the channel.

In a platform context, the command first publishes the release again as the
newest one of its channel. That can start updates of other unpaused targets that
follow the channel, even with --paused. To pause a target without publishing,
use 'cluster releases target pause'.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(channel) == "" {
				return fmt.Errorf("--channel is required")
			}
			ctxCfg, ctxErr := loadActiveContextLax()
			if clusterID == "" {
				if ctxErr != nil {
					return ctxErr
				}
				clusterID = ctxCfg.ClusterID
			}
			if strings.TrimSpace(clusterID) == "" {
				selected, selectErr := promptSelectCluster(cmd)
				if selectErr != nil {
					return selectErr
				}
				clusterID = selected.GetClusterId()
			}
			qm, rpcCtxCfg, releaseRepos, cleanup, err := edgeReleaseQMClientForCommand(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			defer func() { _ = qm.Close() }()
			channel, err = normalizeReleaseTargetChannel(channel)
			if err != nil {
				return err
			}
			targetVersion := normalizeReleaseTargetVersion(version)
			if shouldPublishReleaseForTarget(rpcCtxCfg) {
				if _, publishErr := publishEdgeReleaseFromGitOpsResolvedRepos(cmd, qm, rpcCtxCfg, releaseRepos, channel, firstNonEmpty(targetVersion, "latest"), "", ""); publishErr != nil {
					return fmt.Errorf("publish selected GitOps release before target update: %w", publishErr)
				}
			} else if ensureErr := ensureReleaseTargetExists(cmd, qm, rpcCtxCfg, channel, targetVersion); ensureErr != nil {
				return ensureErr
			}
			cctx, cancel := clusterNodesRPCContext(cmd.Context(), rpcCtxCfg, edgeReleaseSyncRPCTimeout)
			defer cancel()
			return runReleaseTargetSet(cctx, cmd.OutOrStdout(), qm, &quartermasterpb.ClusterReleaseTarget{
				ClusterId:       clusterID,
				Channel:         channel,
				TargetVersion:   targetVersion,
				RolloutPlanJson: firstNonEmpty(strings.TrimSpace(rolloutPlan), "{}"),
				Paused:          paused,
			})
		},
	}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster ID or slug (defaults to active context)")
	cmd.Flags().StringVar(&channel, "channel", "", "release track")
	cmd.Flags().StringVar(&version, "version", "", "target version (empty follows channel head)")
	cmd.Flags().BoolVar(&paused, "paused", false, "save the target paused; without this flag it is unpaused")
	cmd.Flags().StringVar(&rolloutPlan, "rollout-plan", "{}", "rollout plan JSON; replaces the stored plan")
	return cmd
}

// runReleaseTargetSet persists a fully-built release target and renders the
// result. The caller owns all validation, persona-gated publishing, and target
// construction; this seam covers only the SetClusterReleaseTarget call + render.
func runReleaseTargetSet(ctx context.Context, w io.Writer, qm edgeReleaseQMClient, target *quartermasterpb.ClusterReleaseTarget) error {
	resp, err := qm.SetClusterReleaseTarget(ctx, &quartermasterpb.SetClusterReleaseTargetRequest{Target: target})
	if err != nil {
		return err
	}
	t := resp.GetTarget()
	ux.Result(w, []ux.ResultField{{
		Key:    "release-target",
		OK:     true,
		Detail: fmt.Sprintf("cluster=%s track=%s version=%s paused=%t", t.GetClusterId(), t.GetChannel(), firstNonEmpty(t.GetTargetVersion(), "latest"), t.GetPaused()),
	}})
	return nil
}

func shouldPublishReleaseForTarget(ctxCfg fwcfg.Context) bool {
	return ctxCfg.Persona == fwcfg.PersonaPlatform && strings.TrimSpace(ctxCfg.Auth.ServiceToken) != ""
}

func normalizeReleaseTargetVersion(version string) string {
	version = strings.TrimSpace(version)
	if strings.EqualFold(version, "latest") {
		return ""
	}
	return version
}

func normalizeReleaseTargetChannel(channel string) (string, error) {
	channel = strings.ToLower(strings.TrimSpace(channel))
	switch channel {
	case "stable", "rc":
		return channel, nil
	default:
		return "", fmt.Errorf("unsupported persisted release channel %q (use target sync --version candidate to resolve the GitOps candidate selector)", channel)
	}
}

func ensureReleaseTargetExists(cmd *cobra.Command, qm *qmclient.GRPCClient, ctxCfg fwcfg.Context, channel, version string) error {
	return ensureReleaseTargetExistsContext(cmd.Context(), qm, ctxCfg, channel, version)
}

func ensureReleaseTargetExistsContext(ctx context.Context, qm *qmclient.GRPCClient, ctxCfg fwcfg.Context, channel, version string) error {
	var resp *quartermasterpb.ListEdgeReleasesResponse
	err := retryEdgeReleaseSyncRPC(ctx, func() error {
		cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, edgeReleaseSyncRPCTimeout)
		defer cancel()
		var rpcErr error
		resp, rpcErr = qm.ListEdgeReleases(cctx, &quartermasterpb.ListEdgeReleasesRequest{
			Channel: channel,
			Version: version,
		})
		return rpcErr
	})
	if err != nil {
		return fmt.Errorf("verify edge release catalog: %w", err)
	}
	if len(resp.GetReleases()) > 0 {
		return nil
	}
	if version == "" {
		return fmt.Errorf("no edge releases published for channel %q; a provider context must publish the GitOps release before this owner context can target it", channel)
	}
	return fmt.Errorf("edge release %s/%s is not published; a provider context must publish the GitOps release before this owner context can target it", channel, version)
}

func publishEdgeReleaseFromGitOpsResolvedRepos(cmd *cobra.Command, qm *qmclient.GRPCClient, ctxCfg fwcfg.Context, repos []string, channel, resolved, remoteOS, remoteArch string) (*quartermasterpb.EdgeReleaseResponse, error) {
	manifest, err := gitops.FetchFromRepositories(gitops.FetchOptions{}, repos, channel, resolved)
	if err != nil {
		return nil, err
	}
	catalogChannel, err := edgeReleaseCatalogChannel(manifest)
	if err != nil {
		return nil, err
	}
	return upsertEdgeReleaseManifest(cmd, qm, ctxCfg, manifest, catalogChannel, remoteOS, remoteArch)
}

func edgeReleaseCatalogChannel(manifest *gitops.Manifest) (string, error) {
	if manifest == nil {
		return "", fmt.Errorf("release manifest is required")
	}
	channel, err := fwversion.ChannelForTag(manifest.PlatformVersion)
	if err != nil {
		return "", fmt.Errorf("resolve edge release channel: %w", err)
	}
	return string(channel), nil
}

func upsertEdgeReleaseManifest(cmd *cobra.Command, qm *qmclient.GRPCClient, ctxCfg fwcfg.Context, manifest *gitops.Manifest, channel, remoteOS, remoteArch string) (*quartermasterpb.EdgeReleaseResponse, error) {
	return upsertEdgeReleaseManifestContext(cmd.Context(), qm, ctxCfg, manifest, channel, remoteOS, remoteArch, nil)
}

// upsertEdgeReleaseManifestContext publishes the release at publishedAt. Nil
// means now, which makes it the newest release of its channel.
func upsertEdgeReleaseManifestContext(ctx context.Context, qm *qmclient.GRPCClient, ctxCfg fwcfg.Context, manifest *gitops.Manifest, channel, remoteOS, remoteArch string, publishedAt *timestamppb.Timestamp) (*quartermasterpb.EdgeReleaseResponse, error) {
	components, err := edgeReleaseComponentsFromManifest(manifest, remoteOS, remoteArch)
	if err != nil {
		return nil, err
	}
	componentsJSON, err := json.Marshal(components)
	if err != nil {
		return nil, err
	}
	var resp *quartermasterpb.EdgeReleaseResponse
	err = retryEdgeReleaseSyncRPC(ctx, func() error {
		cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, edgeReleaseSyncRPCTimeout)
		defer cancel()
		var rpcErr error
		resp, rpcErr = qm.UpsertEdgeRelease(cctx, &quartermasterpb.UpsertEdgeReleaseRequest{Release: &quartermasterpb.EdgeRelease{
			Channel:        channel,
			Version:        manifest.PlatformVersion,
			ComponentsJson: string(componentsJSON),
			PublishedAt:    publishedAt,
		}})
		return rpcErr
	})
	return resp, err
}

func syncClusterEdgeReleaseTargetFromGitOps(cmd *cobra.Command, rc *resolvedCluster, selector string, sharedEnv map[string]string) error {
	if rc == nil || rc.Manifest == nil {
		return nil
	}
	selector = strings.TrimSpace(selector)
	if selector == "" {
		selector = rc.Manifest.ResolvedChannel()
	}
	channel, resolved := gitops.ResolveVersion(selector)
	return syncEdgeReleaseTargetResolved(cmd, rc, channel, resolved, selector, sharedEnv, false)
}

// syncClusterEdgeReleaseTargetFollowing is the sync provisioning runs as a side
// effect. A channel selector there only names the track; an exact version that
// `cluster release apply` pinned on that track stays pinned, so provisioning a
// node never lets the edge fleet move past the deployed control plane.
func syncClusterEdgeReleaseTargetFollowing(cmd *cobra.Command, rc *resolvedCluster, selector string, sharedEnv map[string]string) error {
	if rc == nil || rc.Manifest == nil {
		return nil
	}
	selector = strings.TrimSpace(selector)
	if selector == "" {
		selector = rc.Manifest.ResolvedChannel()
	}
	channel, resolved := gitops.ResolveVersion(selector)
	return syncEdgeReleaseTargetResolved(cmd, rc, channel, resolved, selector, sharedEnv, true)
}

// syncClusterEdgeReleaseTargetPinned pins the edge release target to an EXACT (channel, concreteVersion). Used by
// `cluster release apply` and `cluster upgrade --all` so the edge fleet cannot drift onto a NEWER channel build than
// the control plane just deployed: it fetches that exact version and sets it as the concrete target (not "track the
// channel's latest").
func syncClusterEdgeReleaseTargetPinned(cmd *cobra.Command, rc *resolvedCluster, channel, concreteVersion string, sharedEnv map[string]string) error {
	if rc == nil || rc.Manifest == nil {
		return nil
	}
	// Passing the concrete version as the "selector" makes releaseTargetVersionForSelector return the concrete
	// PlatformVersion (a pinned target) rather than "" (track-latest).
	return syncEdgeReleaseTargetResolved(cmd, rc, channel, concreteVersion, concreteVersion, sharedEnv, false)
}

// syncEdgeReleaseTargetResolved preserves each target's operator-owned pause.
// keepPin keeps an exact version when the sync only names its channel.
func syncEdgeReleaseTargetResolved(cmd *cobra.Command, rc *resolvedCluster, channel, fetchVersion, targetSelector string, sharedEnv map[string]string, keepPin bool) (err error) {
	parent := cmd.Context()
	if parent == nil {
		parent = context.Background()
	}
	operationCtx, progress := watchdog.Start(parent, "edge release target sync", edgeReleaseSyncStallWindow)
	defer progress.Stop()
	defer func() { err = progress.Err(err) }()
	originalContext := cmd.Context()
	cmd.SetContext(operationCtx)
	defer cmd.SetContext(originalContext)
	releaseManifest, err := gitops.FetchFromRepositories(gitops.FetchOptions{}, rc.ReleaseRepos, channel, fetchVersion)
	if err != nil {
		return fmt.Errorf("fetch edge release manifest for target sync: %w", err)
	}
	progress.Report("fetched edge release manifest " + releaseManifest.PlatformVersion)
	catalogChannel, err := edgeReleaseCatalogChannel(releaseManifest)
	if err != nil {
		return fmt.Errorf("resolve edge release catalog channel: %w", err)
	}
	targetVersion := releaseTargetVersionForSelector(targetSelector, releaseManifest.PlatformVersion)
	qm, ctxCfg, cleanup, err := edgeReleaseQMClientForGitOpsSync(cmd, rc, sharedEnv)
	if err != nil {
		return fmt.Errorf("connect Quartermaster for edge release target sync: %w", err)
	}
	defer cleanup()
	defer func() { _ = qm.Close() }()

	// Publishing makes this release the head of its channel, which moves every
	// target that follows the channel. Both the targets and the head are read
	// first, because afterwards the release a target came from is unknown.
	head, err := edgeReleaseHead(operationCtx, qm, ctxCfg, catalogChannel)
	if err != nil {
		return err
	}
	publish := shouldPublishReleaseForTarget(ctxCfg)
	nextHead := head.GetVersion()
	if publish {
		nextHead = releaseManifest.PlatformVersion
	}
	clusterIDs := rc.Manifest.AllClusterIDs()
	changes := make([]edgeReleaseTargetChange, 0, len(clusterIDs))
	for _, clusterID := range clusterIDs {
		existing, readErr := existingReleaseTargetWithRetry(operationCtx, qm, ctxCfg, clusterID)
		if readErr != nil {
			return readErr
		}
		changes = append(changes, planEdgeReleaseTargetChange(clusterID, existing, catalogChannel, targetVersion, head.GetVersion(), nextHead, keepPin))
	}
	report := newEdgeReleaseSyncReport(releaseManifest.PlatformVersion, changes)
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w\n%s", err, report)
		}
	}()
	// While a target is paused, Foghorn does not continue unfinished updates of
	// its cluster. So every cluster whose target would be held or moved is
	// checked before the first write. An update can still start after the check.
	if err = refuseUnclearEdgeUpdates(operationCtx, cmd.OutOrStdout(), rc, qm, ctxCfg, changes, progress); err != nil {
		return err
	}
	if publish {
		for i := range changes {
			change := &changes[i]
			if change.hold == nil {
				continue
			}
			saved, saveErr := saveReleaseTargetIfUnchanged(operationCtx, qm, ctxCfg, change.hold, change.current)
			if saveErr != nil {
				report.unsure = change.hold.GetClusterId()
				return fmt.Errorf("pin edge release target for cluster %s before publishing: %w", change.hold.GetClusterId(), saveErr)
			}
			report.held = append(report.held, change.hold.GetClusterId())
			change.current = saved
			progress.Report("edge release target pinned for cluster " + change.hold.GetClusterId())
		}
		// Publishing the head again keeps its time, so it cannot move a target
		// if another release became the head in the meantime.
		var publishedAt *timestamppb.Timestamp
		if head.GetVersion() == releaseManifest.PlatformVersion {
			publishedAt = head.GetPublishedAt()
		}
		if _, publishErr := upsertEdgeReleaseManifestContext(operationCtx, qm, ctxCfg, releaseManifest, catalogChannel, "", "", publishedAt); publishErr != nil {
			report.publish = "may have been published by this run"
			return fmt.Errorf("publish edge release from GitOps manifest: %w", publishErr)
		}
		report.publish = "published by this run"
	} else if existsErr := ensureReleaseTargetExistsContext(operationCtx, qm, ctxCfg, catalogChannel, targetVersion); existsErr != nil {
		return existsErr
	}
	progress.Report("edge release " + releaseManifest.PlatformVersion + " present in the catalog")

	versionsSet := map[string]struct{}{}
	var pausedClusters []string
	for _, change := range changes {
		next := change.next
		if !sameReleaseTarget(change.current, next) {
			if _, saveErr := saveReleaseTargetIfUnchanged(operationCtx, qm, ctxCfg, next, change.current); saveErr != nil {
				report.unsure = next.GetClusterId()
				return fmt.Errorf("set edge release target for cluster %s: %w", next.GetClusterId(), saveErr)
			}
			report.moved = append(report.moved, next.GetClusterId())
		}
		progress.Report("edge release target set for cluster " + next.GetClusterId())
		versionsSet[firstNonEmpty(next.GetTargetVersion(), "latest")] = struct{}{}
		if next.GetPaused() {
			pausedClusters = append(pausedClusters, next.GetClusterId())
		}
	}
	versions := make([]string, 0, len(versionsSet))
	for version := range versionsSet {
		versions = append(versions, version)
	}
	sort.Strings(versions)
	ux.Result(cmd.OutOrStdout(), []ux.ResultField{{
		Key: "edge-release-target",
		OK:  true,
		Detail: fmt.Sprintf("track=%s version=%s clusters=%d paused=%s",
			catalogChannel, firstNonEmpty(strings.Join(versions, ","), "latest"), len(clusterIDs), firstNonEmpty(strings.Join(pausedClusters, ","), "none")),
	}})
	return nil
}

// edgeReleaseTargetChange is what a sync does to one cluster's target.
type edgeReleaseTargetChange struct {
	// current is the target as last read or saved, nil when there is none.
	current *quartermasterpb.ClusterReleaseTarget
	// hold is saved before publishing, nil when publishing cannot move the target.
	hold *quartermasterpb.ClusterReleaseTarget
	next *quartermasterpb.ClusterReleaseTarget
	// moved is true when the sync changes the target's release, or creates it.
	moved bool
}

// edgeReleaseSyncReport is what a sync that stops tells the operator.
type edgeReleaseSyncReport struct {
	release, publish string
	// These were so before this run.
	alreadyPaused, alreadyOnRelease []string
	// held has the clusters pinned before the publish, and moved the ones
	// with a final save.
	held, moved []string
	// unsure is the cluster whose save returned an error.
	unsure string
}

func newEdgeReleaseSyncReport(release string, changes []edgeReleaseTargetChange) *edgeReleaseSyncReport {
	report := &edgeReleaseSyncReport{release: release, publish: "not published by this run"}
	for _, change := range changes {
		clusterID := change.next.GetClusterId()
		if change.current.GetPaused() {
			report.alreadyPaused = append(report.alreadyPaused, clusterID)
		}
		if !change.moved {
			report.alreadyOnRelease = append(report.alreadyOnRelease, clusterID)
		}
	}
	return report
}

func (r *edgeReleaseSyncReport) String() string {
	list := func(clusters []string) string { return firstNonEmpty(strings.Join(clusters, ", "), "none") }
	lines := []string{
		"pinned before publish by this run: " + list(r.held),
		"release " + r.release + ": " + r.publish,
		"moved by this run: " + list(r.moved),
	}
	if len(r.held)+len(r.moved) == 0 && r.unsure == "" && r.publish == "not published by this run" {
		lines = []string{"this run did not publish, pin or move anything"}
	}
	if r.unsure != "" {
		lines = append(lines, "the target of "+r.unsure+" can have been saved although its save returned an error; read it again")
	}
	return strings.Join(append(lines,
		"already paused before this run: "+list(r.alreadyPaused),
		"already on the release before this run: "+list(r.alreadyOnRelease)), "\n")
}

// planEdgeReleaseTargetChange decides one cluster's target. head and nextHead
// are the newest release of channel before and after the sync publishes.
func planEdgeReleaseTargetChange(clusterID string, existing *quartermasterpb.ClusterReleaseTarget, channel, targetVersion, head, nextHead string, keepPin bool) edgeReleaseTargetChange {
	if keepPin {
		targetVersion = retainedPinnedVersion(existing, channel, targetVersion)
	}
	rolloutPlan, paused := releaseTargetControls(existing)
	moved := existing == nil || existing.GetChannel() != channel ||
		firstNonEmpty(strings.TrimSpace(existing.GetTargetVersion()), head) != firstNonEmpty(targetVersion, nextHead)
	change := edgeReleaseTargetChange{current: existing, moved: moved, next: &quartermasterpb.ClusterReleaseTarget{
		ClusterId:       clusterID,
		Channel:         channel,
		TargetVersion:   targetVersion,
		RolloutPlanJson: rolloutPlan,
		// A moved target keeps its pause, so edges update by themselves unless
		// an operator paused them.
		Paused: paused,
	}}
	follows := existing != nil && existing.GetChannel() == channel && strings.TrimSpace(existing.GetTargetVersion()) == ""
	if !follows || head == "" || head == nextHead {
		return change
	}
	// Pin the old head through publication. Keeping the original pause also
	// lets an interrupted sync resume without mistaking this hold for an
	// operator pause.
	hold := &quartermasterpb.ClusterReleaseTarget{
		ClusterId: clusterID, Channel: channel, TargetVersion: head, RolloutPlanJson: rolloutPlan, Paused: paused,
	}
	if !sameReleaseTarget(existing, hold) {
		change.hold = hold
	}
	return change
}

// writes reports whether the sync saves the target.
func (c edgeReleaseTargetChange) writes() bool {
	return c.hold != nil || !sameReleaseTarget(c.current, c.next)
}

// refuseUnclearEdgeUpdates fails when an update can be running in a cluster
// whose target the sync saves. Nothing can skip it.
func refuseUnclearEdgeUpdates(ctx context.Context, out io.Writer, rc *resolvedCluster, qm *qmclient.GRPCClient, ctxCfg fwcfg.Context, changes []edgeReleaseTargetChange, progress *watchdog.Watchdog) error {
	// edgeReleaseQMClientForGitOpsSync returns a context without a name when it
	// used the manifest's own access instead of the active context's.
	fhCtx := ctxCfg
	var accessErr error
	if fhCtx.Name == "" {
		fhCtx, accessErr = manifestLifecycleContext(rc)
	}
	resolver := controlplane.NewResolverWithManifest(fhCtx, rc.Manifest, rc.ManifestPath, rc.AgeKey)
	defer resolver.Close()
	src := &liveEdgeRolloutSource{qm: qm, qmCtx: ctxCfg, fhCtx: fhCtx, resolver: resolver, foghorns: map[string]*fhclient.GRPCClient{}}
	defer src.Close()
	statuses := func(ctx context.Context, clusterID string) ([]*foghorncontrolpb.NodeUpdateStatus, error) {
		if accessErr != nil {
			return nil, accessErr
		}
		return src.NodeStatuses(ctx, clusterID)
	}
	var unclear []string
	for _, change := range changes {
		if !change.writes() {
			continue
		}
		clusterID := change.next.GetClusterId()
		findings, skipped := unclearEdgeUpdates(ctx, qm, ctxCfg, statuses, clusterID)
		for _, finding := range findings {
			unclear = append(unclear, fmt.Sprintf("cluster %s: %s", clusterID, finding))
		}
		for _, edge := range skipped {
			_, _ = fmt.Fprintf(out, "cluster %s: skipped %s\n", clusterID, edge)
		}
		progress.Report("edge update status checked for cluster " + clusterID)
	}
	if len(unclear) > 0 {
		return fmt.Errorf("stopped before a target or release was changed, because an update can be running and changing its target could interrupt it:\n  %s", strings.Join(unclear, "\n  "))
	}
	return nil
}

type edgeUpdateQM interface {
	clusterNodesListQM
	GetCluster(ctx context.Context, clusterID string) (*quartermasterpb.ClusterResponse, error)
}

// unclearEdgeUpdates returns why an update can be running in the cluster, or
// its state is not known. An empty result does not prove that none is running:
// Foghorn reports only its latest saved state of each edge, and an update can
// start right after the read.
//
// The versions that an edge reports do not matter, because an update can still
// run after they match, also for another release.
//
// skipped names the edges that are retired or evicted and that Foghorn does not
// report. A mesh sync makes an offline edge active again, but not these. An
// operator can still return them to service, and a Quartermaster without the
// terminal-status checks still lets their machines connect.
func unclearEdgeUpdates(ctx context.Context, qm edgeUpdateQM, ctxCfg fwcfg.Context, statuses func(context.Context, string) ([]*foghorncontrolpb.NodeUpdateStatus, error), clusterID string) (findings, skipped []string) {
	cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, edgeReleaseSyncRPCTimeout)
	defer cancel()
	cluster, err := qm.GetCluster(cctx, clusterID)
	if err != nil {
		return []string{fmt.Sprintf("the cluster could not be read: %v", err)}, nil
	}
	// Quartermaster lists no edges of an inactive cluster.
	if cluster.GetCluster().GetClusterId() != clusterID || !cluster.GetCluster().GetIsActive() {
		return []string{"the cluster is not active, so its edges cannot be listed"}, nil
	}
	nodes, err := listCapacityNodes(cctx, qm, clusterID)
	if err != nil {
		return []string{fmt.Sprintf("its edges could not be listed: %v", err)}, nil
	}
	// A cluster without edges may have no Foghorn. One with only removed edges
	// is still read, because Foghorn may report them.
	if len(nodes) == 0 {
		return nil, nil
	}
	reported, err := statuses(ctx, clusterID)
	if err != nil {
		return []string{fmt.Sprintf("Foghorn's update status could not be read: %v", err)}, nil
	}

	seen := map[string]bool{}
	for _, edge := range reported {
		name := edge.GetNodeId()
		add := func(format string, args ...any) {
			findings = append(findings, fmt.Sprintf("edge %s "+format, append([]any{name}, args...)...))
		}
		if seen[name] {
			add("is reported twice")
		}
		seen[name] = true
		switch phase := edge.GetPhase(); {
		case phase == "" && (edge.GetTargetRelease() != "" || edge.GetLastError() != "" || edge.GetPhaseDeadline() != "" || edge.GetPhaseUpdatedAt() != ""):
			add("has an incomplete update state")
		case phase != "" && phase != "idle":
			add("has update phase %q for release %q", phase, edge.GetTargetRelease())
		}
		if mode := edge.GetOperationalMode(); mode != "normal" {
			add("is in mode %q, not normal", mode)
		}
		if !edge.GetConnected() {
			add("is not connected to Foghorn")
		}
		if len(edge.GetComponentVersions()) == 0 {
			add("reports no component versions")
		}
	}
	// Foghorn forgets an edge that stays disconnected.
	for _, node := range nodes {
		name, nodeStatus := node.GetNodeId(), node.GetStatus()
		removed := nodeStatus == quartermasterpb.NodeStatusRetired || nodeStatus == quartermasterpb.NodeStatusEvicted
		switch {
		case removed && seen[name]:
			findings = append(findings, fmt.Sprintf("edge %s is %s in Quartermaster, but Foghorn still reports it", name, nodeStatus))
		case removed:
			skipped = append(skipped, fmt.Sprintf("edge %s: it is %s in Quartermaster and Foghorn does not report it; this does not prove that its machine or earlier updates have stopped", name, nodeStatus))
		case !seen[name]:
			findings = append(findings, fmt.Sprintf("edge %s (%s in Quartermaster) is not in Foghorn's status", name, firstNonEmpty(nodeStatus, "no status")))
		}
		delete(seen, name)
	}
	for name := range seen {
		findings = append(findings, fmt.Sprintf("edge %s is in Foghorn's status, but not enrolled in this cluster", name))
	}
	sort.Strings(findings)
	sort.Strings(skipped)
	return findings, skipped
}

func sameReleaseTarget(a, b *quartermasterpb.ClusterReleaseTarget) bool {
	return a != nil && b != nil && a.GetChannel() == b.GetChannel() &&
		strings.TrimSpace(a.GetTargetVersion()) == strings.TrimSpace(b.GetTargetVersion()) &&
		a.GetRolloutPlanJson() == b.GetRolloutPlanJson() && a.GetPaused() == b.GetPaused()
}

// edgeReleaseHead returns the release that targets following channel run, or
// nil when the channel has none.
func edgeReleaseHead(ctx context.Context, qm *qmclient.GRPCClient, ctxCfg fwcfg.Context, channel string) (*quartermasterpb.EdgeRelease, error) {
	var head *quartermasterpb.EdgeRelease
	err := retryEdgeReleaseSyncRPC(ctx, func() error {
		cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, edgeReleaseSyncRPCTimeout)
		defer cancel()
		resp, rpcErr := qm.ListEdgeReleases(cctx, &quartermasterpb.ListEdgeReleasesRequest{Channel: channel})
		if rpcErr == nil && len(resp.GetReleases()) > 0 {
			head = resp.GetReleases()[0]
		}
		return rpcErr
	})
	if err != nil {
		return nil, fmt.Errorf("read the newest edge release of channel %s: %w", channel, err)
	}
	return head, nil
}

// saveReleaseTargetIfUnchanged saves target only while the stored target is
// expected, as it was read. Nil means that there must be none. A retry cannot
// undo a change made after an earlier attempt was saved.
//
// Only the conditional field is set. A Quartermaster without that field saves
// from the other one without a check, and refuses the request when it is empty.
func saveReleaseTargetIfUnchanged(ctx context.Context, qm *qmclient.GRPCClient, ctxCfg fwcfg.Context, target, expected *quartermasterpb.ClusterReleaseTarget) (*quartermasterpb.ClusterReleaseTarget, error) {
	var saved *quartermasterpb.ClusterReleaseTarget
	err := retryEdgeReleaseSyncRPC(ctx, func() error {
		cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, edgeReleaseSyncRPCTimeout)
		defer cancel()
		resp, rpcErr := qm.SetClusterReleaseTarget(cctx, &quartermasterpb.SetClusterReleaseTargetRequest{
			Conditional: &quartermasterpb.ConditionalClusterReleaseTarget{Target: target, Expected: expected},
		})
		saved = resp.GetTarget()
		return rpcErr
	})
	if status.Code(err) == codes.InvalidArgument && status.Convert(err).Message() == "cluster target required" {
		// A newer replica can have saved an earlier attempt whose reply was lost.
		return nil, fmt.Errorf("this Quartermaster replica does not support conditional saves; upgrade every replica, then read the target again before you continue, because an earlier attempt can have been saved: %w", err)
	}
	return saved, err
}

// retainedPinnedVersion keeps an existing exact pin when the requested target
// only names the same channel's track; a new exact version or a channel change
// replaces it.
func retainedPinnedVersion(existing *quartermasterpb.ClusterReleaseTarget, channel, requestedVersion string) string {
	if requestedVersion != "" || existing == nil || existing.GetChannel() != channel {
		return requestedVersion
	}
	return strings.TrimSpace(existing.GetTargetVersion())
}

func retryEdgeReleaseSyncRPC(ctx context.Context, fn func() error) error {
	return retryEdgeReleaseSyncRPCWithBackoff(ctx, edgeReleaseSyncAttempts, edgeReleaseSyncBaseDelay, fn)
}

func retryEdgeReleaseSyncRPCWithBackoff(ctx context.Context, attempts int, baseDelay time.Duration, fn func() error) error {
	if attempts <= 0 {
		attempts = edgeReleaseSyncAttempts
	}
	if baseDelay <= 0 {
		baseDelay = edgeReleaseSyncBaseDelay
	}
	var err error
	for attempt := 0; attempt < attempts; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		err = fn()
		if !isRetryableControlPlaneRPCError(err) || attempt == attempts-1 {
			return err
		}
		timer := time.NewTimer(baseDelay << attempt)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return err
}

func isRetryableControlPlaneRPCError(err error) bool {
	if database.IsRetryablePostgresError(err) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch status.Code(err) {
	case codes.Aborted, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Unavailable:
		return true
	default:
		return false
	}
}

func existingReleaseTargetWithRetry(ctx context.Context, qm *qmclient.GRPCClient, ctxCfg fwcfg.Context, clusterID string) (*quartermasterpb.ClusterReleaseTarget, error) {
	var target *quartermasterpb.ClusterReleaseTarget
	err := retryEdgeReleaseSyncRPC(ctx, func() error {
		cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, edgeReleaseSyncRPCTimeout)
		defer cancel()
		var rpcErr error
		target, rpcErr = existingReleaseTarget(cctx, qm, clusterID)
		return rpcErr
	})
	return target, err
}

// existingReleaseTarget returns the cluster's current target, or nil when it has none.
func existingReleaseTarget(ctx context.Context, qm edgeReleaseQMClient, clusterID string) (*quartermasterpb.ClusterReleaseTarget, error) {
	resp, err := qm.GetClusterReleaseTarget(ctx, &quartermasterpb.GetClusterReleaseTargetRequest{ClusterId: clusterID})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("load existing edge release target for cluster %s: %w", clusterID, err)
	}
	return resp.GetTarget(), nil
}

func existingReleaseTargetControls(ctx context.Context, qm edgeReleaseQMClient, clusterID string) (string, bool, error) {
	target, err := existingReleaseTarget(ctx, qm, clusterID)
	if err != nil {
		return "", false, err
	}
	rolloutPlan, paused := releaseTargetControls(target)
	return rolloutPlan, paused, nil
}

// releaseTargetControls carries an existing target's operator rollout controls into a re-sync.
func releaseTargetControls(target *quartermasterpb.ClusterReleaseTarget) (string, bool) {
	if target == nil {
		return "{}", false
	}
	rolloutPlan := strings.TrimSpace(target.GetRolloutPlanJson())
	if rolloutPlan == "" {
		rolloutPlan = "{}"
	}
	return rolloutPlan, target.GetPaused()
}

func edgeReleaseQMClientForGitOpsSync(cmd *cobra.Command, rc *resolvedCluster, sharedEnv map[string]string) (*qmclient.GRPCClient, fwcfg.Context, func(), error) {
	qm, ctxCfg, cleanup, err := clusterNodesQMClient(cmd)
	if err == nil && rc != nil && contextTargetsManifest(ctxCfg, rc.Manifest) {
		return qm, ctxCfg, cleanup, nil
	}
	if err == nil {
		_ = qm.Close()
		cleanup()
		err = fmt.Errorf("active context cluster %q is not declared by the selected manifest", ctxCfg.ClusterID)
	}
	if rc == nil || rc.Manifest == nil {
		return nil, fwcfg.Context{}, nil, err
	}

	env := sharedEnv
	serviceToken := strings.TrimSpace(env["SERVICE_TOKEN"])
	if serviceToken == "" || internalPKIBootstrapRequired(rc.Manifest) {
		loadedEnv, envErr := rc.SharedEnv()
		if envErr != nil {
			return nil, fwcfg.Context{}, nil, fmt.Errorf("%w; fallback service-token load failed: %w", err, envErr)
		}
		env = loadedEnv
		if serviceToken == "" {
			serviceToken = strings.TrimSpace(env["SERVICE_TOKEN"])
		}
	}
	if serviceToken == "" {
		return nil, fwcfg.Context{}, nil, fmt.Errorf("%w; SERVICE_TOKEN missing from manifest env_files", err)
	}

	port, ok := servicedefs.DefaultGRPCPort("quartermaster")
	if !ok {
		return nil, fwcfg.Context{}, nil, fmt.Errorf("quartermaster default gRPC port is not registered")
	}
	sess, sessErr := remoteaccess.OpenSession(remoteaccess.Options{
		Manifest:      rc.Manifest,
		SSHKeyPath:    stringFlag(cmd, "ssh-key").Value,
		AllowInsecure: isDevProfile(rc.Manifest),
	})
	if sessErr != nil {
		return nil, fwcfg.Context{}, nil, fmt.Errorf("%w; fallback remote access failed: %w", err, sessErr)
	}
	ep, epErr := sess.Endpoint(cmd.Context(), remoteaccess.ServiceTarget{
		Name:            "quartermaster",
		DefaultGRPCPort: port,
	})
	if epErr != nil {
		_ = sess.Close()
		return nil, fwcfg.Context{}, nil, fmt.Errorf("%w; fallback Quartermaster endpoint failed: %w", err, epErr)
	}
	var caPEM string
	if !ep.Insecure && internalPKIBootstrapRequired(rc.Manifest) {
		pki, pkiErr := loadInternalPKIBootstrap(env, filepath.Dir(rc.ManifestPath))
		if pkiErr != nil {
			_ = sess.Close()
			return nil, fwcfg.Context{}, nil, fmt.Errorf("%w; fallback internal CA load failed: %w", err, pkiErr)
		}
		caPEM = pki.CABundlePEM
	}
	fallbackQM, qmErr := qmclient.NewGRPCClient(qmclient.GRPCConfig{
		GRPCAddr:      ep.DialAddr,
		Timeout:       edgeReleaseSyncRPCTimeout,
		Logger:        logging.NewLogger(),
		ServiceToken:  serviceToken,
		AllowInsecure: ep.Insecure,
		ServerName:    ep.ServerName,
		CACertPEM:     caPEM,
	})
	if qmErr != nil {
		_ = sess.Close()
		return nil, fwcfg.Context{}, nil, fmt.Errorf("%w; fallback Quartermaster client failed: %w", err, qmErr)
	}
	return fallbackQM, fwcfg.Context{
		Persona: fwcfg.PersonaPlatform,
		Auth:    fwcfg.Auth{ServiceToken: serviceToken},
	}, func() { _ = sess.Close() }, nil
}

func contextTargetsManifest(ctxCfg fwcfg.Context, manifest *inventory.Manifest) bool {
	if manifest == nil {
		return false
	}
	clusterID := strings.TrimSpace(ctxCfg.ClusterID)
	if clusterID == "" {
		return false
	}
	for _, manifestClusterID := range manifest.AllClusterIDs() {
		if clusterID == manifestClusterID {
			return true
		}
	}
	return false
}

func edgeReleaseQMClientForCommand(cmd *cobra.Command) (*qmclient.GRPCClient, fwcfg.Context, []string, func(), error) {
	qm, ctxCfg, cleanup, err := clusterNodesQMClient(cmd)
	if err == nil {
		return qm, ctxCfg, nil, cleanup, nil
	}
	rc, rcErr := resolveClusterManifest(cmd)
	if rcErr != nil {
		return nil, fwcfg.Context{}, nil, nil, err
	}
	qm, ctxCfg, qmCleanup, qmErr := edgeReleaseQMClientForGitOpsSync(cmd, rc, nil)
	if qmErr != nil {
		rc.Cleanup()
		return nil, fwcfg.Context{}, nil, nil, qmErr
	}
	return qm, ctxCfg, rc.ReleaseRepos, func() {
		qmCleanup()
		rc.Cleanup()
	}, nil
}

func releaseTargetVersionForSelector(selector, platformVersion string) string {
	switch strings.ToLower(strings.TrimSpace(selector)) {
	case "", "latest", "stable", "candidate", "rc":
		return ""
	default:
		return strings.TrimSpace(platformVersion)
	}
}

func newClusterReleaseTargetGetCmd() *cobra.Command {
	var clusterID string
	cmd := &cobra.Command{
		Use:   "get",
		Short: "Show a cluster edge release target",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctxCfg, err := loadActiveContextLax()
			if err != nil {
				return err
			}
			if clusterID == "" {
				clusterID = ctxCfg.ClusterID
			}
			if strings.TrimSpace(clusterID) == "" {
				selected, selectErr := promptSelectCluster(cmd)
				if selectErr != nil {
					return selectErr
				}
				clusterID = selected.GetClusterId()
			}
			qm, rpcCtxCfg, cleanup, err := clusterNodesQMClient(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			defer func() { _ = qm.Close() }()
			cctx, cancel := clusterNodesRPCContext(cmd.Context(), rpcCtxCfg, 15*time.Second)
			defer cancel()
			return runReleaseTargetGet(cctx, cmd.OutOrStdout(), qm, clusterID)
		},
	}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster ID or slug (defaults to active context)")
	return cmd
}

// runReleaseTargetGet fetches and renders a cluster's edge release target.
func runReleaseTargetGet(ctx context.Context, w io.Writer, qm edgeReleaseQMClient, clusterID string) error {
	resp, err := qm.GetClusterReleaseTarget(ctx, &quartermasterpb.GetClusterReleaseTargetRequest{ClusterId: clusterID})
	if err != nil {
		return err
	}
	target := resp.GetTarget()
	_, _ = fmt.Fprintf(w, "cluster=%s track=%s version=%s paused=%t rollout_plan=%s\n", target.GetClusterId(), target.GetChannel(), firstNonEmpty(target.GetTargetVersion(), "latest"), target.GetPaused(), target.GetRolloutPlanJson())
	return nil
}

// releaseTargetPauseQM has the only Quartermaster calls that `target pause`
// makes. Neither can publish a release.
type releaseTargetPauseQM interface {
	GetClusterReleaseTarget(ctx context.Context, req *quartermasterpb.GetClusterReleaseTargetRequest) (*quartermasterpb.ClusterReleaseTargetResponse, error)
	SetClusterReleaseTarget(ctx context.Context, req *quartermasterpb.SetClusterReleaseTargetRequest) (*quartermasterpb.ClusterReleaseTargetResponse, error)
}

const releaseTargetPauseWarning = "The pause stops new updates only once each Foghorn has read it; a Foghorn that had already read the target can still start updates. " +
	"It does not cancel updates that were already sent, and does not clear a drained or fenced edge. " +
	"This save is not conditional: the command cannot detect a change that was made between its last read and its save and that the save replaced. " +
	"Do not run other target changes at the same time."

const (
	edgeUpdateStuckWarning = "Pausing does not stop anything that was already sent. Foghorn does not continue unfinished updates while the target is paused, so an update can get stuck and its edge can stay drained or fenced."
	edgeUpdateNoneFound    = "The status shows no unfinished update. That does not prove that no update is running."

	edgeCheckNotDone   = "not_checked"
	edgeCheckClear     = "clear"
	edgeCheckUnclear   = "unclear"
	edgeCheckConfirmed = "unclear_confirmed"
)

// edgeCheckText is the text output for each edgeCheck value.
var edgeCheckText = map[string]string{
	edgeCheckNotDone:   "not checked",
	edgeCheckClear:     "clear",
	edgeCheckUnclear:   "unclear, not confirmed",
	edgeCheckConfirmed: "unclear, confirmed by the operator",
}

func newClusterReleaseTargetPauseCmd() *cobra.Command {
	var clusterID string
	var acceptStuck bool
	cmd := &cobra.Command{
		Use:   "pause --cluster-id <cluster>",
		Short: "Pause a cluster's existing edge release target without changing anything else",
		Long: `Pause one existing edge release target. The channel, version and rollout plan
stay as they are. The command never publishes or syncs a release, never creates
a target, and works with Quartermaster v0.3.16 and later. It needs a platform
context.

It first checks the status of the cluster's edges. If an update can be running,
or its state is not known, you must type the cluster ID to confirm, or pass
--accept-update-may-get-stuck. ` + edgeUpdateStuckWarning + `

Then it saves the target once and reads it again. It fails if the target is then
not exactly what it read plus the pause, and it does not save again or put an
older value back. Run it again only after you have read the target.

` + releaseTargetPauseWarning,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			clusterID = strings.TrimSpace(clusterID)
			if clusterID == "" {
				return fmt.Errorf("--cluster-id is required")
			}
			// Manifest and context notices must not mix with the result.
			out := cmd.OutOrStdout()
			cmd.SetOut(cmd.ErrOrStderr())
			defer cmd.SetOut(out)
			qm, ctxCfg, cleanup, err := clusterNodesQMClient(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			defer func() { _ = qm.Close() }()
			statuses := func(ctx context.Context, clusterID string) ([]*foghorncontrolpb.NodeUpdateStatus, error) {
				fhCtx, resolver, fhCleanup, accessErr := clusterLifecycleAccess(cmd)
				if accessErr != nil {
					return nil, accessErr
				}
				defer fhCleanup()
				src := &liveEdgeRolloutSource{fhCtx: fhCtx, resolver: resolver, foghorns: map[string]*fhclient.GRPCClient{}}
				defer src.Close()
				return src.NodeStatuses(ctx, clusterID)
			}
			confirm := func(result *releaseTargetPause) error {
				result.UnclearEdges, result.SkippedEdges = unclearEdgeUpdates(cmd.Context(), qm, ctxCfg, statuses, clusterID)
				if len(result.UnclearEdges) == 0 {
					result.EdgeCheck, result.UpdateCheck = edgeCheckClear, edgeUpdateNoneFound
					return nil
				}
				result.EdgeCheck = edgeCheckUnclear
				result.UpdateCheck = "An update can be running, or its state is not known. " + edgeUpdateStuckWarning
				if acceptStuck {
					result.EdgeCheck = edgeCheckConfirmed
					return nil
				}
				if result.Result == "already_paused" {
					return fmt.Errorf("the target of cluster %s is already paused and nothing was saved, but an update can be running or its state is not known (%s); do not start a planned rollout, or pass --accept-update-may-get-stuck to accept that an update can get stuck",
						clusterID, strings.Join(result.UnclearEdges, "; "))
				}
				if err := confirmPauseWithUnclearUpdates(cmd, clusterID, *result); err != nil {
					return err
				}
				result.EdgeCheck = edgeCheckConfirmed
				return nil
			}
			result, pauseErr := pauseReleaseTarget(cmd.Context(), qm, ctxCfg, clusterID, confirm)
			if err := printReleaseTargetPause(out, result, output == "json"); err != nil {
				return errors.Join(pauseErr, err)
			}
			return pauseErr
		},
	}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster ID (required)")
	cmd.Flags().BoolVar(&acceptStuck, "accept-update-may-get-stuck", false, "pause without asking even if an update can be running or its state is not known; accepts that the update can get stuck")
	return cmd
}

// confirmPauseWithUnclearUpdates asks for the cluster ID on stderr.
func confirmPauseWithUnclearUpdates(cmd *cobra.Command, clusterID string, result releaseTargetPause) error {
	w := cmd.ErrOrStderr()
	for _, finding := range result.UnclearEdges {
		_, _ = fmt.Fprintf(w, "unclear: %s\n", finding)
	}
	for _, edge := range result.SkippedEdges {
		_, _ = fmt.Fprintf(w, "skipped: %s\n", edge)
	}
	_, _ = fmt.Fprintf(w, "%s\nType the cluster ID %s to pause its target anyway: ", result.UpdateCheck, clusterID)
	typed, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil || strings.TrimRight(typed, "\r\n") != clusterID {
		return fmt.Errorf("the pause of cluster %s was not confirmed (%s); type the cluster ID, or pass --accept-update-may-get-stuck to accept that an update can get stuck",
			clusterID, strings.Join(result.UnclearEdges, "; "))
	}
	return nil
}

type releaseTargetPause struct {
	ClusterID string `json:"cluster_id"`
	// Result is paused, already_paused, no_target, not_confirmed, refused,
	// changed or unconfirmed.
	Result string `json:"result"`
	// EdgeCheck is one of the edgeCheck values. It says nothing about whether
	// the target was saved; only Result does.
	EdgeCheck string `json:"edge_check"`
	// UpdateCheck says what the status check means. UnclearEdges is what it
	// found. Both are empty when the pause stopped before the check.
	UpdateCheck  string   `json:"update_check,omitempty"`
	UnclearEdges []string `json:"unclear_edges,omitempty"`
	// SkippedEdges names the removed edges that the check left out, and why.
	SkippedEdges []string `json:"skipped_edges,omitempty"`
	// Read is the target that the save was based on. Now is the target as last
	// read, nil when it is unknown or there is none.
	Read    *releaseTargetListEntry `json:"read,omitempty"`
	Now     *releaseTargetListEntry `json:"now,omitempty"`
	Changes []string                `json:"changes,omitempty"`
	Warning string                  `json:"warning"`
}

func printReleaseTargetPause(w io.Writer, result releaseTargetPause, outputJSON bool) error {
	if outputJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(result)
	}
	_, _ = fmt.Fprintf(w, "cluster=%s result=%s\n", result.ClusterID, strings.ReplaceAll(result.Result, "_", " "))
	if result.Now != nil {
		_, _ = fmt.Fprintf(w, "now: %s\n", result.Now.line())
	}
	for _, change := range result.Changes {
		_, _ = fmt.Fprintf(w, "changed: %s\n", change)
	}
	_, _ = fmt.Fprintf(w, "edge check: %s\n", edgeCheckText[result.EdgeCheck])
	for _, finding := range result.UnclearEdges {
		_, _ = fmt.Fprintf(w, "unclear: %s\n", finding)
	}
	for _, edge := range result.SkippedEdges {
		_, _ = fmt.Fprintf(w, "skipped: %s\n", edge)
	}
	if result.UpdateCheck != "" {
		_, _ = fmt.Fprintln(w, result.UpdateCheck)
	}
	_, err := fmt.Fprintln(w, result.Warning)
	return err
}

// pauseReleaseTarget pauses the target with one unconditional save, which is
// the only kind that a Quartermaster without conditional saves accepts. Using
// it for every Quartermaster keeps one behavior, with no fallback. confirm
// checks the cluster's edges between the two reads, so a change made while it
// waits for the operator is seen.
func pauseReleaseTarget(ctx context.Context, qm releaseTargetPauseQM, ctxCfg fwcfg.Context, clusterID string, confirm func(*releaseTargetPause) error) (releaseTargetPause, error) {
	result := releaseTargetPause{ClusterID: clusterID, Result: "refused", EdgeCheck: edgeCheckNotDone, Warning: releaseTargetPauseWarning}
	// read returns nil when the cluster has no target.
	read := func(ctx context.Context) (*quartermasterpb.ClusterReleaseTarget, error) {
		result.Now = nil
		cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, edgeReleaseSyncRPCTimeout)
		defer cancel()
		resp, err := qm.GetClusterReleaseTarget(cctx, &quartermasterpb.GetClusterReleaseTargetRequest{ClusterId: clusterID})
		if status.Code(err) == codes.NotFound {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		entry, err := newReleaseTargetListEntry(resp.GetTarget())
		if err != nil {
			return nil, err
		}
		if entry.ClusterID != clusterID {
			return nil, fmt.Errorf("quartermaster returned the target of cluster %q", entry.ClusterID)
		}
		result.Now = &entry
		return resp.GetTarget(), nil
	}
	noTarget := func(when string) error {
		result.Result = "no_target"
		return fmt.Errorf("cluster %s has no target%s; this command does not create one", clusterID, when)
	}

	first, err := read(ctx)
	if err != nil {
		return result, fmt.Errorf("read the target of cluster %s: %w", clusterID, err)
	}
	if first == nil {
		return result, noTarget("")
	}
	if first.GetPaused() {
		result.Result = "already_paused"
		// Separate statements, because confirm changes result.
		checkErr := confirm(&result)
		return result, checkErr
	}
	if planErr := rolloutPlanSurvivesSave(first.GetRolloutPlanJson()); planErr != nil {
		return result, fmt.Errorf("the rollout plan of cluster %s cannot be saved unchanged: %w", clusterID, planErr)
	}
	if err = confirm(&result); err != nil {
		result.Result = "not_confirmed"
		return result, err
	}
	last, err := read(ctx)
	if err != nil {
		return result, fmt.Errorf("read the target of cluster %s again before the save: %w", clusterID, err)
	}
	if last == nil {
		return result, noTarget(" any more")
	}
	result.Changes = releaseTargetChanges(first, last)
	if !first.GetUpdatedAt().AsTime().Equal(last.GetUpdatedAt().AsTime()) {
		result.Changes = append(result.Changes, "update time")
	}
	if len(result.Changes) > 0 {
		result.Result = "changed"
		return result, fmt.Errorf("the target of cluster %s changed before the save (%s); read it again", clusterID, strings.Join(result.Changes, ", "))
	}
	result.Read = result.Now

	want := &quartermasterpb.ClusterReleaseTarget{
		ClusterId:       clusterID,
		Channel:         last.GetChannel(),
		TargetVersion:   last.GetTargetVersion(),
		RolloutPlanJson: last.GetRolloutPlanJson(),
		Paused:          true,
	}
	saveErr := func() error {
		cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, edgeReleaseSyncRPCTimeout)
		defer cancel()
		// The shared client would otherwise send the save again later, over a
		// newer change.
		_, rpcErr := qm.SetClusterReleaseTarget(clients.WithSingleAttempt(cctx), &quartermasterpb.SetClusterReleaseTargetRequest{Target: want})
		return rpcErr
	}()

	// Reads the target even when the save ended because ctx was canceled.
	now, readErr := read(context.WithoutCancel(ctx))
	if now != nil {
		result.Changes = releaseTargetChanges(want, now)
	}
	if saveErr != nil {
		result.Result = "unconfirmed"
		return result, fmt.Errorf("the save for cluster %s returned an error, and %s; unless Quartermaster refused the save, it can still be saved after this read, so read the target again before any other change: %w",
			clusterID, describePausedTarget(now, result.Changes, readErr), errors.Join(saveErr, readErr))
	}
	switch {
	case readErr != nil:
		result.Result = "unconfirmed"
		return result, fmt.Errorf("the save for cluster %s succeeded, but the target is unknown because it could not be read again: %w", clusterID, readErr)
	case now == nil:
		return result, noTarget(" after the save")
	case len(result.Changes) > 0:
		result.Result = "changed"
		return result, fmt.Errorf("the target of cluster %s is not what was saved (%s); nothing was put back, so read it again", clusterID, strings.Join(result.Changes, ", "))
	}
	result.Result = "paused"
	return result, nil
}

func describePausedTarget(now *quartermasterpb.ClusterReleaseTarget, changes []string, readErr error) string {
	switch {
	case readErr != nil:
		return "the target is unknown"
	case now == nil:
		return "the cluster now has no target"
	case !now.GetPaused():
		return "the target is not paused now (" + strings.Join(changes, ", ") + ")"
	case len(changes) > 0:
		return "the target is now paused, but has other changes (" + strings.Join(changes, ", ") + ")"
	default:
		return "the target is now paused, with nothing else changed"
	}
}

// releaseTargetChanges names the values that differ between from and to.
func releaseTargetChanges(from, to *quartermasterpb.ClusterReleaseTarget) []string {
	var changes []string
	add := func(name, before, after string) {
		if before != after {
			changes = append(changes, fmt.Sprintf("%s %s -> %s", name, before, after))
		}
	}
	add("track", from.GetChannel(), to.GetChannel())
	add("version", firstNonEmpty(from.GetTargetVersion(), "follows-channel"), firstNonEmpty(to.GetTargetVersion(), "follows-channel"))
	add("paused", fmt.Sprint(from.GetPaused()), fmt.Sprint(to.GetPaused()))
	add("rollout plan", from.GetRolloutPlanJson(), to.GetRolloutPlanJson())
	return changes
}

// rolloutPlanSurvivesSave refuses a plan that Quartermaster would change. It
// decodes a plan and encodes it again before it saves it, so a number that
// float64 cannot hold, or that prints differently, would not stay the same.
func rolloutPlanSurvivesSave(plan string) error {
	var saved map[string]any
	if err := json.Unmarshal([]byte(plan), &saved); err != nil {
		return fmt.Errorf("it is not a JSON object: %w", err)
	}
	encoded, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	exact := func(raw []byte) (value any, decodeErr error) {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		decodeErr = dec.Decode(&value)
		return value, decodeErr
	}
	before, err := exact([]byte(plan))
	if err != nil {
		return err
	}
	after, err := exact(encoded)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(before, after) {
		return fmt.Errorf("it has a number that Quartermaster would change")
	}
	return nil
}

// releaseTargetLister is the only Quartermaster call that `target list` makes.
type releaseTargetLister interface {
	ListClusterReleaseTargets(ctx context.Context, req *quartermasterpb.ListClusterReleaseTargetsRequest) (*quartermasterpb.ListClusterReleaseTargetsResponse, error)
}

const releaseTargetListNote = "Quartermaster returns no total, so this command cannot confirm that the list is complete. " +
	"It shows the targets at the time of the read; they can change right after it. " +
	"A cluster with no target is not listed, even if it has edges."

func newClusterReleaseTargetListCmd() *cobra.Command {
	var following string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the edge release targets of every cluster, inside and outside the manifest",
		Long: `List every edge release target in Quartermaster. Use it before publishing a
release to find the targets that publishing can move. It changes nothing and
needs a platform context. ` + releaseTargetListNote + `

With --manifest, --gitops-dir, --github-repo or --cluster, it also shows which
clusters are in that manifest and which manifest clusters have no target.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("unpaused-following") {
				channel, err := normalizeReleaseTargetChannel(following)
				if err != nil {
					return err
				}
				following = channel
			}
			// Manifest and context notices must not mix with the list.
			out := cmd.OutOrStdout()
			cmd.SetOut(cmd.ErrOrStderr())
			defer cmd.SetOut(out)
			var manifest *inventory.Manifest
			if clusterManifestSelected(cmd) {
				rc, err := resolveClusterManifest(cmd)
				if err != nil {
					return err
				}
				if rc.Cleanup != nil {
					defer rc.Cleanup()
				}
				manifest = rc.Manifest
			}
			qm, ctxCfg, cleanup, err := clusterNodesQMClient(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			defer func() { _ = qm.Close() }()
			cctx, cancel := clusterNodesRPCContext(cmd.Context(), ctxCfg, edgeReleaseSyncRPCTimeout)
			defer cancel()
			return runReleaseTargetList(cctx, out, qm, manifest, following, output == "json")
		},
	}
	cmd.Flags().StringVar(&following, "unpaused-following", "", "show only unpaused targets that follow this channel (stable or rc); totals still count every target")
	return cmd
}

type releaseTargetListEntry struct {
	ClusterID      string          `json:"cluster_id"`
	Channel        string          `json:"channel"`
	PinnedVersion  string          `json:"pinned_version,omitempty"`
	FollowsChannel bool            `json:"follows_channel"`
	Paused         bool            `json:"paused"`
	RolloutPlan    json.RawMessage `json:"rollout_plan"`
	UpdatedAt      time.Time       `json:"updated_at"`
	// InManifest is nil when no manifest was selected.
	InManifest *bool `json:"in_manifest,omitempty"`
}

// newReleaseTargetListEntry refuses a target that lacks a value every stored
// target has.
func newReleaseTargetListEntry(target *quartermasterpb.ClusterReleaseTarget) (releaseTargetListEntry, error) {
	entry := releaseTargetListEntry{
		ClusterID:     strings.TrimSpace(target.GetClusterId()),
		Channel:       strings.TrimSpace(target.GetChannel()),
		PinnedVersion: strings.TrimSpace(target.GetTargetVersion()),
		Paused:        target.GetPaused(),
		RolloutPlan:   json.RawMessage(target.GetRolloutPlanJson()),
		UpdatedAt:     target.GetUpdatedAt().AsTime(),
	}
	entry.FollowsChannel = entry.PinnedVersion == ""
	if entry.ClusterID == "" || entry.Channel == "" || !json.Valid(entry.RolloutPlan) || target.GetUpdatedAt().CheckValid() != nil {
		return entry, fmt.Errorf("quartermaster returned an incomplete target for cluster %q", entry.ClusterID)
	}
	return entry, nil
}

func (e releaseTargetListEntry) line() string {
	return fmt.Sprintf("cluster=%s track=%s version=%s paused=%t updated=%s rollout_plan=%s", e.ClusterID, e.Channel,
		firstNonEmpty(e.PinnedVersion, "follows-channel"), e.Paused, e.UpdatedAt.Format(time.RFC3339Nano), e.RolloutPlan)
}

type releaseTargetList struct {
	Total             int            `json:"total"`
	UnpausedFollowing map[string]int `json:"unpaused_following"`
	// Filter is the channel that Targets is limited to. Total and
	// UnpausedFollowing always count every target.
	Filter                        string                   `json:"unpaused_following_filter,omitempty"`
	CompleteConfirmed             bool                     `json:"complete_confirmed"`
	Note                          string                   `json:"note"`
	ManifestClustersWithoutTarget []string                 `json:"manifest_clusters_without_target,omitempty"`
	Targets                       []releaseTargetListEntry `json:"targets"`
}

// runReleaseTargetList prints only after it has checked the whole answer.
func runReleaseTargetList(ctx context.Context, w io.Writer, qm releaseTargetLister, manifest *inventory.Manifest, following string, outputJSON bool) error {
	resp, err := qm.ListClusterReleaseTargets(ctx, &quartermasterpb.ListClusterReleaseTargetsRequest{})
	if err != nil {
		switch status.Code(err) {
		// Quartermaster answers InvalidArgument to a login that may read only
		// the targets of its own clusters.
		case codes.InvalidArgument, codes.PermissionDenied, codes.Unauthenticated:
			return fmt.Errorf("this login cannot list every target; use a platform context with the service token: %w", err)
		case codes.Unimplemented:
			return fmt.Errorf("this Quartermaster does not support listing release targets: %w", err)
		default:
			return fmt.Errorf("list release targets: %w", err)
		}
	}
	list, err := buildReleaseTargetList(resp.GetTargets(), manifest, following)
	if err != nil {
		return err
	}
	if outputJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(list)
	}
	for _, target := range list.Targets {
		line := target.line()
		if target.InManifest != nil {
			line += fmt.Sprintf(" in_manifest=%t", *target.InManifest)
		}
		_, _ = fmt.Fprintln(w, line)
	}
	_, _ = fmt.Fprintf(w, "\n%d targets\n", list.Total)
	for _, channel := range []string{"stable", "rc"} {
		count, subject := list.UnpausedFollowing[channel], "unpaused targets follow"
		if count == 1 {
			subject = "unpaused target follows"
		}
		_, _ = fmt.Fprintf(w, "%d %s %s\n", count, subject, channel)
	}
	if len(list.ManifestClustersWithoutTarget) > 0 {
		_, _ = fmt.Fprintf(w, "manifest clusters without a target: %s\n", strings.Join(list.ManifestClustersWithoutTarget, ", "))
	}
	_, _ = fmt.Fprintln(w, list.Note)
	return nil
}

func buildReleaseTargetList(targets []*quartermasterpb.ClusterReleaseTarget, manifest *inventory.Manifest, following string) (releaseTargetList, error) {
	list := releaseTargetList{
		UnpausedFollowing: map[string]int{"stable": 0, "rc": 0},
		Filter:            following,
		Note:              releaseTargetListNote,
		Targets:           []releaseTargetListEntry{},
	}
	withoutTarget := map[string]struct{}{}
	if manifest != nil {
		for _, clusterID := range manifest.AllClusterIDs() {
			withoutTarget[clusterID] = struct{}{}
		}
	}
	listed := map[string]struct{}{}
	for _, target := range targets {
		entry, err := newReleaseTargetListEntry(target)
		if err != nil {
			return releaseTargetList{}, fmt.Errorf("%w; no list was printed", err)
		}
		if _, duplicate := listed[entry.ClusterID]; duplicate {
			return releaseTargetList{}, fmt.Errorf("quartermaster returned the target of cluster %q twice; no list was printed", entry.ClusterID)
		}
		listed[entry.ClusterID] = struct{}{}
		if manifest != nil {
			_, inManifest := withoutTarget[entry.ClusterID]
			entry.InManifest = &inManifest
			delete(withoutTarget, entry.ClusterID)
		}
		unpausedFollower := entry.FollowsChannel && !entry.Paused
		if unpausedFollower {
			list.UnpausedFollowing[entry.Channel]++
		}
		list.Total++
		if following == "" || (unpausedFollower && entry.Channel == following) {
			list.Targets = append(list.Targets, entry)
		}
	}
	sort.Slice(list.Targets, func(i, j int) bool { return list.Targets[i].ClusterID < list.Targets[j].ClusterID })
	for clusterID := range withoutTarget {
		list.ManifestClustersWithoutTarget = append(list.ManifestClustersWithoutTarget, clusterID)
	}
	sort.Strings(list.ManifestClustersWithoutTarget)
	return list, nil
}

type edgeReleaseArtifactSpec struct {
	ArtifactURL      string `json:"artifact_url"`
	Checksum         string `json:"checksum"`
	DebugArtifactURL string `json:"debug_artifact_url,omitempty"`
	DebugChecksum    string `json:"debug_checksum,omitempty"`
}

type edgeReleaseComponentSpec struct {
	Version   string                             `json:"version"`
	Artifacts map[string]edgeReleaseArtifactSpec `json:"artifacts,omitempty"`
	Variants  map[string]edgeReleaseVariantSpec  `json:"variants,omitempty"`
}

type edgeReleaseVariantSpec struct {
	Artifacts map[string]edgeReleaseArtifactSpec `json:"artifacts"`
}

func edgeReleaseComponentsFromManifest(manifest *gitops.Manifest, remoteOS, remoteArch string) (map[string]edgeReleaseComponentSpec, error) {
	if (strings.TrimSpace(remoteOS) == "") != (strings.TrimSpace(remoteArch) == "") {
		return nil, fmt.Errorf("--os and --arch must be provided together")
	}
	components := map[string]edgeReleaseComponentSpec{}
	if info, err := manifest.GetServiceInfo("helmsman"); err == nil {
		artifacts, err := edgeServiceArtifacts(info, remoteOS, remoteArch)
		if err != nil {
			return nil, err
		}
		components["helmsman"] = edgeReleaseComponentSpec{
			Version:   strings.TrimSpace(info.Version),
			Artifacts: artifacts,
		}
		if err := validateEdgeReleaseComponent("helmsman", components["helmsman"]); err != nil {
			return nil, err
		}
	}
	if dep := manifest.GetExternalDependency("mistserver"); dep != nil {
		artifacts, err := edgeExternalArtifacts(dep, remoteOS, remoteArch)
		if err != nil {
			return nil, err
		}
		components["mist"] = edgeReleaseComponentSpec{
			Version:   firstNonEmpty(strings.TrimSpace(dep.ReleaseTag), strings.TrimSpace(dep.Digest), strings.TrimSpace(dep.ReleaseURL), strings.TrimSpace(dep.Image)),
			Artifacts: artifacts,
			Variants:  edgeExternalVariants(dep, remoteOS, remoteArch),
		}
		if err := validateEdgeReleaseComponent("mist", components["mist"]); err != nil {
			return nil, err
		}
	}
	if dep := manifest.GetExternalDependency("caddy"); dep != nil {
		artifacts, err := edgeExternalArtifacts(dep, remoteOS, remoteArch)
		if err != nil {
			if platformFilterSet(remoteOS, remoteArch) {
				return nil, err
			}
		} else {
			components["caddy"] = edgeReleaseComponentSpec{
				Version:   firstNonEmpty(strings.TrimSpace(dep.ReleaseTag), strings.TrimSpace(dep.Digest), strings.TrimSpace(dep.ReleaseURL), strings.TrimSpace(dep.Image)),
				Artifacts: artifacts,
			}
			if err := validateEdgeReleaseComponent("caddy", components["caddy"]); err != nil {
				return nil, err
			}
		}
	}
	if _, ok := components["caddy"]; !ok {
		if infra := manifest.GetInfrastructure("caddy"); infra != nil {
			artifacts, err := edgeInfraArtifacts(infra, remoteOS, remoteArch)
			if err != nil {
				if platformFilterSet(remoteOS, remoteArch) {
					return nil, err
				}
			} else {
				components["caddy"] = edgeReleaseComponentSpec{
					Version:   strings.TrimSpace(infra.Version),
					Artifacts: artifacts,
				}
				if err := validateEdgeReleaseComponent("caddy", components["caddy"]); err != nil {
					return nil, err
				}
			}
		}
	}
	if _, ok := components["caddy"]; !ok {
		if info, err := manifest.GetServiceInfo("caddy"); err == nil {
			artifacts, err := edgeServiceArtifacts(info, remoteOS, remoteArch)
			if err != nil {
				return nil, err
			}
			components["caddy"] = edgeReleaseComponentSpec{
				Version:   strings.TrimSpace(info.Version),
				Artifacts: artifacts,
			}
			if err := validateEdgeReleaseComponent("caddy", components["caddy"]); err != nil {
				return nil, err
			}
		}
	}
	if !edgeReleaseHasUpdateableComponent(components) {
		filter := "any platform"
		if platformFilterSet(remoteOS, remoteArch) {
			filter = platformArtifactName(remoteOS, remoteArch)
		}
		return nil, fmt.Errorf("release manifest has no updateable edge components for %s", filter)
	}
	return components, nil
}

func edgeServiceArtifacts(info *gitops.ServiceInfo, remoteOS, remoteArch string) (map[string]edgeReleaseArtifactSpec, error) {
	if info == nil {
		return nil, fmt.Errorf("service info missing")
	}
	if platformFilterSet(remoteOS, remoteArch) {
		artifact, err := info.GetBinary(remoteOS, remoteArch)
		if err != nil {
			return nil, err
		}
		return map[string]edgeReleaseArtifactSpec{
			platformKey(remoteOS, remoteArch): {
				ArtifactURL: artifact.URL,
				Checksum:    artifact.Checksum,
			},
		}, nil
	}
	artifacts := make(map[string]edgeReleaseArtifactSpec, len(info.Binaries))
	for name, artifact := range info.Binaries {
		key, ok := platformKeyFromArtifactName(name)
		if !ok {
			return nil, fmt.Errorf("%s binary has invalid platform key %q", info.Name, name)
		}
		artifacts[key] = edgeReleaseArtifactSpec{ArtifactURL: artifact.URL, Checksum: artifact.Checksum}
	}
	if len(artifacts) == 0 {
		return nil, fmt.Errorf("%s has no binary artifacts", info.Name)
	}
	return artifacts, nil
}

// edgeReleasePlatforms are the platforms edge nodes can report; artifact
// maps are keyed by these so the Foghorn reconciler's node platform lookup
// matches.
var edgeReleasePlatforms = [][2]string{
	{"linux", "amd64"},
	{"linux", "arm64"},
	{"darwin", "amd64"},
	{"darwin", "arm64"},
}

func edgeExternalArtifacts(dep *gitops.ExternalDependency, remoteOS, remoteArch string) (map[string]edgeReleaseArtifactSpec, error) {
	if dep == nil {
		return nil, fmt.Errorf("external dependency missing")
	}
	// External dependency binaries keep their full release asset filenames
	// (mistserver-linux-amd64-<tag>.tar.gz, docker-tag.txt, debug bundles),
	// so artifacts are resolved per platform token — never by treating the
	// filename itself as a platform key.
	if platformFilterSet(remoteOS, remoteArch) {
		name := platformArtifactName(remoteOS, remoteArch)
		artifact := dep.RuntimeBinaryForPlatform(name)
		if artifact == nil {
			return nil, fmt.Errorf("%s has no runtime binary for %s", dep.Name, name)
		}
		return map[string]edgeReleaseArtifactSpec{
			platformKey(remoteOS, remoteArch): externalArtifactSpec(dep, name, artifact),
		}, nil
	}
	artifacts := make(map[string]edgeReleaseArtifactSpec, len(edgeReleasePlatforms))
	for _, p := range edgeReleasePlatforms {
		name := platformArtifactName(p[0], p[1])
		artifact := dep.RuntimeBinaryForPlatform(name)
		if artifact == nil {
			continue
		}
		artifacts[platformKey(p[0], p[1])] = externalArtifactSpec(dep, name, artifact)
	}
	if len(artifacts) == 0 {
		return nil, fmt.Errorf("%s has no runtime binary artifacts", dep.Name)
	}
	return artifacts, nil
}

func externalArtifactSpec(dep *gitops.ExternalDependency, platform string, artifact *gitops.ExternalBinary) edgeReleaseArtifactSpec {
	spec := edgeReleaseArtifactSpec{ArtifactURL: artifact.URL, Checksum: artifact.Checksum}
	if debug := dep.DebugBinaryForPlatform(platform); debug != nil {
		spec.DebugArtifactURL, spec.DebugChecksum = debug.URL, debug.Checksum
	}
	return spec
}

func edgeExternalVariants(dep *gitops.ExternalDependency, remoteOS, remoteArch string) map[string]edgeReleaseVariantSpec {
	variants := map[string]edgeReleaseVariantSpec{}
	if dep == nil || dep.ReleaseIndex == nil {
		return variants
	}
	for profile, indexed := range dep.ReleaseIndex.Profiles {
		profile = strings.ToLower(strings.TrimSpace(profile))
		if profile == "" || profile == "cpu" {
			continue
		}
		artifacts := map[string]edgeReleaseArtifactSpec{}
		for platform, selected := range indexed.Platforms {
			key, ok := platformKeyFromArtifactName(platform)
			if !ok || selected.Artifact == nil {
				continue
			}
			if platformFilterSet(remoteOS, remoteArch) && key != platformKey(remoteOS, remoteArch) {
				continue
			}
			artifacts[key] = edgeReleaseArtifactSpec{
				ArtifactURL: selected.Artifact.URL,
				Checksum:    selected.Artifact.Checksum,
			}
		}
		if len(artifacts) > 0 {
			variants[profile] = edgeReleaseVariantSpec{Artifacts: artifacts}
		}
	}
	return variants
}

func edgeInfraArtifacts(infra *gitops.InfrastructureEntry, remoteOS, remoteArch string) (map[string]edgeReleaseArtifactSpec, error) {
	if infra == nil {
		return nil, fmt.Errorf("infrastructure dependency missing")
	}
	if platformFilterSet(remoteOS, remoteArch) {
		name := platformArtifactName(remoteOS, remoteArch)
		artifact := infra.GetArtifact(name)
		if artifact == nil {
			return nil, fmt.Errorf("%s has no binary for %s", infra.Name, name)
		}
		return map[string]edgeReleaseArtifactSpec{
			platformKey(remoteOS, remoteArch): {
				ArtifactURL: artifact.URL,
				Checksum:    artifact.Checksum,
			},
		}, nil
	}
	artifacts := make(map[string]edgeReleaseArtifactSpec, len(infra.Artifacts))
	for _, artifact := range infra.Artifacts {
		key, ok := platformKeyFromArtifactName(artifact.Arch)
		if !ok {
			return nil, fmt.Errorf("%s binary has invalid platform key %q", infra.Name, artifact.Arch)
		}
		artifacts[key] = edgeReleaseArtifactSpec{ArtifactURL: artifact.URL, Checksum: artifact.Checksum}
	}
	if len(artifacts) == 0 {
		return nil, fmt.Errorf("%s has no binary artifacts", infra.Name)
	}
	return artifacts, nil
}

func platformFilterSet(remoteOS, remoteArch string) bool {
	return strings.TrimSpace(remoteOS) != "" || strings.TrimSpace(remoteArch) != ""
}

func platformArtifactName(osName, arch string) string {
	return strings.ToLower(strings.TrimSpace(osName)) + "-" + strings.ToLower(strings.TrimSpace(arch))
}

func platformKey(osName, arch string) string {
	return strings.ToLower(strings.TrimSpace(osName)) + "/" + strings.ToLower(strings.TrimSpace(arch))
}

func platformKeyFromArtifactName(name string) (string, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return "", false
	}
	if strings.Contains(name, "/") {
		parts := strings.Split(name, "/")
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			return parts[0] + "/" + parts[1], true
		}
		return "", false
	}
	parts := strings.SplitN(name, "-", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", false
	}
	return parts[0] + "/" + parts[1], true
}

func edgeReleaseHasUpdateableComponent(components map[string]edgeReleaseComponentSpec) bool {
	for _, component := range []string{"helmsman", "mist", "caddy"} {
		if _, ok := components[component]; ok {
			return true
		}
	}
	return false
}

func validateEdgeReleaseComponent(component string, values edgeReleaseComponentSpec) error {
	if strings.TrimSpace(values.Version) == "" {
		return fmt.Errorf("%s version required", component)
	}
	if len(values.Artifacts) == 0 {
		return fmt.Errorf("%s artifacts required", component)
	}
	for platform, artifact := range values.Artifacts {
		if _, ok := platformKeyFromArtifactName(platform); !ok {
			return fmt.Errorf("%s artifact platform %q invalid", component, platform)
		}
		if strings.TrimSpace(artifact.ArtifactURL) == "" {
			return fmt.Errorf("%s artifact_url required for %s", component, platform)
		}
		if strings.TrimSpace(artifact.Checksum) == "" {
			return fmt.Errorf("%s checksum required for %s", component, platform)
		}
		if err := validateEdgeReleaseChecksum(artifact.Checksum); err != nil {
			return fmt.Errorf("%s checksum invalid for %s: %w", component, platform, err)
		}
	}
	for profile, variant := range values.Variants {
		if strings.TrimSpace(profile) == "" || len(variant.Artifacts) == 0 {
			return fmt.Errorf("%s variant %q artifacts required", component, profile)
		}
		for platform, artifact := range variant.Artifacts {
			if _, ok := platformKeyFromArtifactName(platform); !ok {
				return fmt.Errorf("%s variant %q artifact platform %q invalid", component, profile, platform)
			}
			if strings.TrimSpace(artifact.ArtifactURL) == "" {
				return fmt.Errorf("%s variant %q artifact_url required for %s", component, profile, platform)
			}
			if err := validateEdgeReleaseChecksum(artifact.Checksum); err != nil {
				return fmt.Errorf("%s variant %q checksum invalid for %s: %w", component, profile, platform, err)
			}
		}
	}
	return nil
}

func validateEdgeReleaseChecksum(value string) error {
	value = strings.TrimSpace(value)
	algo, digest, ok := strings.Cut(value, ":")
	if !ok {
		algo, digest = "sha256", value
	}
	var hexLen int
	switch strings.ToLower(strings.TrimSpace(algo)) {
	case "sha256":
		hexLen = sha256.Size * 2
	case "sha512":
		hexLen = sha512.Size * 2
	default:
		return fmt.Errorf("unsupported checksum algorithm %q", algo)
	}
	digest = strings.TrimSpace(digest)
	if len(digest) != hexLen {
		return fmt.Errorf("digest must be %d hex characters", hexLen)
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return fmt.Errorf("digest must be hex: %w", err)
	}
	return nil
}
