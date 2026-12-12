package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/internal/controlplane"
	"frameworks/cli/internal/ux"
	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	edgeRolloutStatusCommand   = "frameworks cluster edges rollout status"
	edgeRolloutPollInterval    = 15 * time.Second
	edgeRolloutRPCTimeout      = 20 * time.Second
	edgeRolloutComponentSchema = "config_schema"
)

// edgeRolloutExpectation is what one cluster's edges should run: the release
// target Quartermaster holds and the component versions of that release.
type edgeRolloutExpectation struct {
	ClusterID     string            `json:"cluster_id"`
	TargetRelease string            `json:"target_release"` // channel:version, as Foghorn records it
	Paused        bool              `json:"paused"`
	Components    map[string]string `json:"expected_component_versions"`
}

// edgeRolloutSource is what the rollout check reads: the expectation and the
// enrolled edges from Quartermaster, and each node's update state from the
// cluster's Foghorn.
type edgeRolloutSource interface {
	Expectation(ctx context.Context, clusterID string) (edgeRolloutExpectation, error)
	EnrolledEdges(ctx context.Context, clusterID string) ([]string, error)
	NodeStatuses(ctx context.Context, clusterID string) ([]*foghorncontrolpb.NodeUpdateStatus, error)
}

type edgeNodeRolloutState string

const (
	edgeNodeConverged edgeNodeRolloutState = "converged"
	edgeNodeFailed    edgeNodeRolloutState = "failed"
	edgeNodePending   edgeNodeRolloutState = "not converged"
	edgeNodeUnmanaged edgeNodeRolloutState = "not updated automatically"
	edgeNodeMissing   edgeNodeRolloutState = "not connected to Foghorn"
	edgeNodePaused    edgeNodeRolloutState = "target paused"
)

type edgeNodeRollout struct {
	ClusterID  string                   `json:"cluster_id"`
	NodeID     string                   `json:"node_id"`
	State      edgeNodeRolloutState     `json:"state"`
	Phase      string                   `json:"phase,omitempty"`
	LastError  string                   `json:"last_error,omitempty"`
	Deadline   string                   `json:"deadline,omitempty"`
	Connected  bool                     `json:"connected"`
	Components map[string]string        `json:"reported_component_versions,omitempty"`
	Artifacts  *edgeArtifactObservation `json:"artifacts,omitempty"`
	// Behind lists "component current->want" for each expected component the
	// node does not report at the target version.
	Behind []string `json:"behind,omitempty"`
	// Reported is false for a node Foghorn did not report at all; Attempt is
	// nil when the Foghorn that reported it predates attempt reporting.
	Reported bool                                      `json:"reported"`
	Attempt  *foghorncontrolpb.NodeUpdateAttemptStatus `json:"attempt,omitempty"`
	// MistProof is the node's newest check of its installed MistServer; nil
	// from a Helmsman or Foghorn that does not report one.
	MistProof *foghorncontrolpb.NodeMistPackageProof `json:"mist_package_proof,omitempty"`
	// HostProfile is the node's host profile convergence, apart from its
	// release; nil from a Foghorn that predates host profiles.
	HostProfile *foghorncontrolpb.NodeHostProfile `json:"host_profile,omitempty"`
}

// mistProofFails reports whether the installed MistServer did not match its
// package file list. A package without a list proves nothing either way.
func mistProofFails(proof *foghorncontrolpb.NodeMistPackageProof) bool {
	if proof == nil {
		return false
	}
	switch proof.GetState() {
	case "verified", "no_list":
		return false
	}
	return true
}

// mistProofText renders the check as "state (detail)".
func mistProofText(proof *foghorncontrolpb.NodeMistPackageProof) string {
	version := dashIfEmpty(proof.GetVersion())
	switch {
	case proof.GetState() == "verified":
		return fmt.Sprintf("verified (%d files, %s)", proof.GetFilesChecked(), version)
	case !mistProofFails(proof):
		return fmt.Sprintf("%s (%s)", proof.GetState(), version)
	case proof.GetFilesFailed() > 0:
		return fmt.Sprintf("%s (%d of %d files failed, %s: %s)", proof.GetState(), proof.GetFilesFailed(), proof.GetFilesChecked(), version, strings.Join(proof.GetFailures(), "; "))
	}
	return fmt.Sprintf("%s (%s: %s)", proof.GetState(), version, strings.Join(proof.GetFailures(), "; "))
}

// attemptLine is the second line of a reported node: its saved attempt, its
// last saved result and the last Mist package sent to it.
func (n edgeNodeRollout) attemptLine() string {
	if n.Attempt == nil {
		return "attempt: not reported (Foghorn before v0.3.18)"
	}
	a := n.Attempt
	line := "attempt=" + noneIfEmpty(a.GetAttemptId())
	switch a.GetIncludesMist() {
	case "included":
		line += " (includes Mist)"
	case "unknown":
		line += " (Mist unknown)"
	}
	if a.GetLastResultOutcome() == "" {
		line += " last_result=none"
	} else {
		line += fmt.Sprintf(" last_result=%s attempt=%s at %s", a.GetLastResultOutcome(), noneIfEmpty(a.GetLastResultAttemptId()), a.GetLastResultReceivedAt())
		if a.GetLastResultComponents() != "" {
			line += " [" + a.GetLastResultComponents() + "]"
		}
	}
	if a.GetLastMistPackage() == "" {
		return line + " last_mist=none"
	}
	return line + fmt.Sprintf(" last_mist=%s %s at %s", a.GetLastMistPackage(), a.GetLastMistVersion(), a.GetLastMistSentAt())
}

func noneIfEmpty(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// edgeClusterRollout is one cluster's evaluated rollout; Err is set when the
// cluster's state could not be read.
type edgeClusterRollout struct {
	Expectation edgeRolloutExpectation
	Nodes       []edgeNodeRollout
	Err         error
}

type edgeRolloutOutcome struct {
	Clusters []edgeClusterRollout
}

func (o edgeRolloutOutcome) count(state edgeNodeRolloutState) int {
	n := 0
	for _, cluster := range o.Clusters {
		for _, node := range cluster.Nodes {
			if node.State == state {
				n++
			}
		}
	}
	return n
}

func (o edgeRolloutOutcome) unreadable() int {
	n := 0
	for _, cluster := range o.Clusters {
		if cluster.Err != nil {
			n++
		}
	}
	return n
}

// Converged is true only when every cluster was read and every node runs the
// target versions.
func (o edgeRolloutOutcome) Converged() bool {
	if o.unreadable() > 0 {
		return false
	}
	for _, cluster := range o.Clusters {
		for _, node := range cluster.Nodes {
			if node.State != edgeNodeConverged {
				return false
			}
		}
	}
	return true
}

// settled reports whether waiting longer cannot change the outcome: no node is
// still on its way to the target.
func (o edgeRolloutOutcome) settled() bool {
	if o.unreadable() > 0 {
		return false
	}
	for _, cluster := range o.Clusters {
		for _, node := range cluster.Nodes {
			if node.State == edgeNodePending || node.State == edgeNodeMissing {
				return false
			}
		}
	}
	return true
}

// evaluateEdgeNode classifies one node against its cluster's expectation. A
// node counts as converged only when it reports every expected component at
// the target version; a phase that failed for this target is a failure even
// when some components already moved.
func evaluateEdgeNode(exp edgeRolloutExpectation, status *foghorncontrolpb.NodeUpdateStatus) edgeNodeRollout {
	node := edgeNodeRollout{
		ClusterID:   exp.ClusterID,
		NodeID:      status.GetNodeId(),
		Phase:       status.GetPhase(),
		LastError:   status.GetLastError(),
		Deadline:    status.GetPhaseDeadline(),
		Reported:    true,
		Connected:   status.GetConnected(),
		Attempt:     status.GetAttempt(),
		MistProof:   status.GetMistPackageProof(),
		HostProfile: status.GetHostProfile(),
	}
	reported := map[string]string{}
	for _, cv := range status.GetComponentVersions() {
		reported[cv.GetComponent()] = cv.GetVersion()
	}
	node.Components = reported
	components := make([]string, 0, len(exp.Components))
	for component := range exp.Components {
		components = append(components, component)
	}
	sort.Strings(components)
	for _, component := range components {
		want := exp.Components[component]
		if got := reported[component]; got != want {
			node.Behind = append(node.Behind, fmt.Sprintf("%s %s->%s", component, dashIfEmpty(got), want))
		}
	}
	switch {
	case status.GetPhase() == "failed" && status.GetTargetRelease() == exp.TargetRelease:
		node.State = edgeNodeFailed
	// Its installed MistServer is not the package it reports.
	case mistProofFails(node.MistProof):
		node.State = edgeNodeFailed
	case len(node.Behind) == 0:
		node.State = edgeNodeConverged
	// Foghorn reports an edge it has no connection for with its saved
	// update, so the phase and deadline show what is still open.
	case !status.GetConnected():
		node.State = edgeNodeMissing
	case !status.GetAutomaticUpdates():
		node.State = edgeNodeUnmanaged
	case exp.Paused:
		node.State = edgeNodePaused
	default:
		node.State = edgeNodePending
	}
	return node
}

func evaluateEdgeCluster(ctx context.Context, src edgeRolloutSource, clusterID string) edgeClusterRollout {
	// A cluster with no enrolled edges has nothing to roll out, and may have no
	// Foghorn to ask; it is settled without reading the release or Foghorn.
	enrolled, err := src.EnrolledEdges(ctx, clusterID)
	if err != nil {
		return edgeClusterRollout{Expectation: edgeRolloutExpectation{ClusterID: clusterID}, Err: fmt.Errorf("list enrolled edges from Quartermaster: %w", err)}
	}
	if len(enrolled) == 0 {
		return edgeClusterRollout{Expectation: edgeRolloutExpectation{ClusterID: clusterID}}
	}
	exp, err := src.Expectation(ctx, clusterID)
	if err != nil {
		return edgeClusterRollout{Expectation: edgeRolloutExpectation{ClusterID: clusterID}, Err: err}
	}
	result := edgeClusterRollout{Expectation: exp}
	statuses, err := src.NodeStatuses(ctx, clusterID)
	if err != nil {
		result.Err = fmt.Errorf("read node update state from Foghorn: %w", err)
		return result
	}
	seen := map[string]bool{}
	for _, status := range statuses {
		if status == nil {
			continue
		}
		seen[status.GetNodeId()] = true
		result.Nodes = append(result.Nodes, evaluateEdgeNode(exp, status))
	}
	// Foghorn forgets a node that stays disconnected past its eviction grace,
	// so an edge whose new Helmsman never came back can be absent from its
	// report entirely. Quartermaster's enrollment is the expected set.
	for _, nodeID := range enrolled {
		if seen[nodeID] {
			continue
		}
		result.Nodes = append(result.Nodes, edgeNodeRollout{ClusterID: clusterID, NodeID: nodeID, State: edgeNodeMissing})
	}
	sort.Slice(result.Nodes, func(i, j int) bool { return result.Nodes[i].NodeID < result.Nodes[j].NodeID })
	if err := applyDoneProof(ctx, src, &result); err != nil {
		result.Err = fmt.Errorf("read the done proof from Foghorn: %w", err)
	}
	return result
}

// edgeCompletionSource reads Foghorn's done proof: from its saved rows alone,
// whether every named edge runs the release with no update open.
type edgeCompletionSource interface {
	Completion(ctx context.Context, clusterID string, nodeIDs []string, exp edgeRolloutExpectation) (*foghorncontrolpb.GetClusterUpdateCompletionResponse, error)
}

// applyDoneProof checks a cluster whose edges all report the target versions
// against Foghorn's done proof, which also sees saved updates that are still
// open. An edge the proof does not count as done is not converged. A Foghorn
// before the proof answers Unimplemented, and the versions decide.
func applyDoneProof(ctx context.Context, src edgeRolloutSource, result *edgeClusterRollout) error {
	completion, ok := src.(edgeCompletionSource)
	if !ok || len(result.Nodes) == 0 {
		return nil
	}
	nodeIDs := make([]string, 0, len(result.Nodes))
	for _, node := range result.Nodes {
		if node.State != edgeNodeConverged {
			return nil
		}
		nodeIDs = append(nodeIDs, node.NodeID)
	}
	resp, err := completion.Completion(ctx, result.Expectation.ClusterID, nodeIDs, result.Expectation)
	if status.Code(err) == codes.Unimplemented {
		return nil
	}
	if err != nil {
		return err
	}
	proof := make(map[string]*foghorncontrolpb.NodeUpdateCompletion, len(resp.GetNodes()))
	for _, node := range resp.GetNodes() {
		proof[node.GetNodeId()] = node
	}
	for i := range result.Nodes {
		node := &result.Nodes[i]
		answer := proof[node.NodeID]
		switch answer.GetState() {
		case "done":
		case "failed":
			node.State, node.Phase = edgeNodeFailed, answer.GetPhase()
		default:
			node.State = edgeNodePending
			if answer.GetPhase() != "" {
				node.Phase = answer.GetPhase()
			}
			if answer.GetDetail() != "" {
				node.Behind = append(node.Behind, answer.GetDetail())
			}
		}
	}
	return nil
}

func evaluateEdgeRollout(ctx context.Context, src edgeRolloutSource, clusterIDs []string) edgeRolloutOutcome {
	outcome := edgeRolloutOutcome{}
	for _, clusterID := range clusterIDs {
		outcome.Clusters = append(outcome.Clusters, evaluateEdgeCluster(ctx, src, clusterID))
	}
	return outcome
}

// waitEdgeRollout polls until every node is converged or settled in a state
// waiting cannot change, a node fails, or wait passes. A zero wait reads once.
func waitEdgeRollout(ctx context.Context, w io.Writer, src edgeRolloutSource, clusterIDs []string, wait, interval time.Duration) edgeRolloutOutcome {
	deadline := time.Now().Add(wait)
	for {
		outcome := evaluateEdgeRollout(ctx, src, clusterIDs)
		if outcome.Converged() || outcome.settled() || outcome.count(edgeNodeFailed) > 0 || !time.Now().Before(deadline) || ctx.Err() != nil {
			return outcome
		}
		_, _ = fmt.Fprintf(w, "  waiting for edges: %d converged, %d not converged, %d failed, %d cluster(s) unreadable (up to %s more)\n",
			outcome.count(edgeNodeConverged), outcome.count(edgeNodePending)+outcome.count(edgeNodeMissing), outcome.count(edgeNodeFailed), outcome.unreadable(), time.Until(deadline).Round(time.Second))
		for _, cluster := range outcome.Clusters {
			if cluster.Err != nil {
				_, _ = fmt.Fprintf(w, "    cluster %s unreadable: %v\n", cluster.Expectation.ClusterID, cluster.Err)
			}
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return evaluateEdgeRollout(context.WithoutCancel(ctx), src, clusterIDs)
		case <-timer.C:
		}
	}
}

func renderEdgeRollout(w io.Writer, outcome edgeRolloutOutcome) {
	for _, cluster := range outcome.Clusters {
		exp := cluster.Expectation
		if cluster.Err != nil {
			ux.Warn(w, fmt.Sprintf("cluster %s: edge rollout state unknown: %v", exp.ClusterID, cluster.Err))
			continue
		}
		_, _ = fmt.Fprintf(w, "  cluster %s target=%s%s\n", exp.ClusterID, dashIfEmpty(exp.TargetRelease), pausedSuffix(exp.Paused))
		if len(cluster.Nodes) == 0 {
			_, _ = fmt.Fprintln(w, "    no edge nodes")
		}
		for _, node := range cluster.Nodes {
			line := fmt.Sprintf("    %s  %s", node.NodeID, node.State)
			if node.Phase != "" {
				line += " phase=" + node.Phase
			}
			if node.Deadline != "" && (node.State == edgeNodePending || node.State == edgeNodeMissing) {
				line += " deadline=" + node.Deadline
			}
			if node.MistProof != nil {
				line += " mist_proof=" + mistProofText(node.MistProof)
			}
			if node.HostProfile != nil {
				line += " host_profile=" + hostProfileText(node.HostProfile)
			}
			if len(node.Behind) > 0 {
				line += " behind=[" + strings.Join(node.Behind, ", ") + "]"
			}
			if node.LastError != "" {
				line += fmt.Sprintf(" last_error=%q", node.LastError)
			}
			_, _ = fmt.Fprintln(w, line)
			if node.Reported {
				_, _ = fmt.Fprintf(w, "      %s %s\n", node.NodeID, node.attemptLine())
			}
		}
	}
}

func pausedSuffix(paused bool) string {
	if paused {
		return " (paused)"
	}
	return ""
}

// hostProfileSummary is the host profile verdict over the reported nodes,
// kept apart from the release verdict: a node can run the target release with
// its host profile still pending, and the release never claims it. Empty
// when no node reported a host profile.
func (o edgeRolloutOutcome) hostProfileSummary() (string, bool) {
	total, applied := 0, 0
	byState := map[string]int{}
	var revision uint32
	for _, cluster := range o.Clusters {
		for _, node := range cluster.Nodes {
			if node.HostProfile == nil {
				continue
			}
			total++
			revision = max(revision, node.HostProfile.GetDesiredRevision())
			if node.HostProfile.GetState() == "applied" {
				applied++
				continue
			}
			byState[node.HostProfile.GetState()]++
		}
	}
	if total == 0 {
		return "", true
	}
	text := fmt.Sprintf("Host profile revision %d applied on %d/%d edge(s)", revision, applied, total)
	if applied == total {
		return text, true
	}
	states := make([]string, 0, len(byState))
	for state, n := range byState {
		states = append(states, fmt.Sprintf("%d %s", n, state))
	}
	sort.Strings(states)
	return text + " (" + strings.Join(states, ", ") + "); `frameworks cluster doctor` shows why", false
}

// reportEdgeRollout renders the outcome and its verdict. It returns an error
// only when a node failed its update; an unconverged fleet is a warning that
// names the command to follow up with.
func reportEdgeRollout(w io.Writer, outcome edgeRolloutOutcome, waited time.Duration) error {
	renderEdgeRollout(w, outcome)
	if summary, converged := outcome.hostProfileSummary(); summary != "" {
		if converged {
			ux.Success(w, summary)
		} else {
			ux.Warn(w, summary)
		}
	}
	failed := outcome.count(edgeNodeFailed)
	if failed > 0 {
		ux.Fail(w, fmt.Sprintf("Edge rollout failed on %d node(s); inspect with `%s` and the Foghorn logs", failed, edgeRolloutStatusCommand))
		return fmt.Errorf("edge rollout failed on %d node(s)", failed)
	}
	if outcome.Converged() {
		ux.Success(w, "All edges run the target release")
		return nil
	}
	notConverged := outcome.count(edgeNodePending) + outcome.count(edgeNodeMissing) + outcome.count(edgeNodeUnmanaged) + outcome.count(edgeNodePaused)
	detail := fmt.Sprintf("%d edge node(s) have not converged", notConverged)
	if unreadable := outcome.unreadable(); unreadable > 0 {
		detail += fmt.Sprintf(" and %d cluster(s) could not be read", unreadable)
	}
	if waited > 0 {
		detail += fmt.Sprintf(" after waiting %s", waited)
	}
	ux.Warn(w, fmt.Sprintf("EDGES NOT CONVERGED: %s. Follow up with `%s --wait 15m`.", detail, edgeRolloutStatusCommand))
	return nil
}

func reportEdgeRolloutJSON(w io.Writer, outcome edgeRolloutOutcome) error {
	type clusterObservation struct {
		Expectation edgeRolloutExpectation `json:"expectation"`
		Nodes       []edgeNodeRollout      `json:"nodes"`
		Error       string                 `json:"error,omitempty"`
	}
	clusters := make([]clusterObservation, 0, len(outcome.Clusters))
	for _, c := range outcome.Clusters {
		entry := clusterObservation{Expectation: c.Expectation, Nodes: c.Nodes}
		if c.Err != nil {
			entry.Error = c.Err.Error()
		}
		clusters = append(clusters, entry)
	}
	if err := json.NewEncoder(w).Encode(struct {
		ObservedAt time.Time            `json:"observed_at"`
		Converged  bool                 `json:"converged"`
		Clusters   []clusterObservation `json:"clusters"`
	}{time.Now().UTC(), outcome.Converged(), clusters}); err != nil {
		return err
	}
	if failed := outcome.count(edgeNodeFailed); failed > 0 {
		return fmt.Errorf("edge rollout failed on %d node(s)", failed)
	}
	return nil
}

// edgeReleaseExpectation turns a cluster release target and its catalog
// release into the versions every edge of the cluster must report. The
// reconciler applies the first release ListEdgeReleases returns for the
// target's channel and version; this reads the same one.
func edgeReleaseExpectation(ctx context.Context, qm edgeReleaseQMClient, clusterID string) (edgeRolloutExpectation, error) {
	target, err := existingReleaseTarget(ctx, qm, clusterID)
	if err != nil {
		return edgeRolloutExpectation{}, err
	}
	if target == nil {
		return edgeRolloutExpectation{}, fmt.Errorf("cluster %s has no edge release target", clusterID)
	}
	releases, err := qm.ListEdgeReleases(ctx, &quartermasterpb.ListEdgeReleasesRequest{
		Channel: strings.TrimSpace(target.GetChannel()),
		Version: strings.TrimSpace(target.GetTargetVersion()),
	})
	if err != nil {
		return edgeRolloutExpectation{}, fmt.Errorf("list edge releases: %w", err)
	}
	if len(releases.GetReleases()) == 0 {
		return edgeRolloutExpectation{}, fmt.Errorf("edge release %s/%s is not published", target.GetChannel(), firstNonEmpty(target.GetTargetVersion(), "latest"))
	}
	release := releases.GetReleases()[0]
	var components map[string]struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(release.GetComponentsJson()), &components); err != nil {
		return edgeRolloutExpectation{}, fmt.Errorf("parse edge release %s/%s components: %w", release.GetChannel(), release.GetVersion(), err)
	}
	exp := edgeRolloutExpectation{
		ClusterID:     clusterID,
		TargetRelease: release.GetChannel() + ":" + release.GetVersion(),
		Paused:        target.GetPaused(),
		Components:    map[string]string{},
	}
	for name, component := range components {
		if name == edgeRolloutComponentSchema || strings.TrimSpace(component.Version) == "" {
			continue
		}
		exp.Components[name] = strings.TrimSpace(component.Version)
	}
	return exp, nil
}

// liveEdgeRolloutSource reads Quartermaster through one client and each
// cluster's Foghorn through the lifecycle resolver.
type liveEdgeRolloutSource struct {
	qm       *qmclient.GRPCClient
	qmCtx    fwcfg.Context
	fhCtx    fwcfg.Context
	resolver *controlplane.Resolver
	foghorns map[string]*fhclient.GRPCClient
}

func (s *liveEdgeRolloutSource) Close() {
	for _, fh := range s.foghorns {
		_ = fh.Close()
	}
}

func (s *liveEdgeRolloutSource) Expectation(ctx context.Context, clusterID string) (edgeRolloutExpectation, error) {
	cctx, cancel := clusterNodesRPCContext(ctx, s.qmCtx, edgeRolloutRPCTimeout)
	defer cancel()
	return edgeReleaseExpectation(cctx, s.qm, clusterID)
}

func (s *liveEdgeRolloutSource) EnrolledEdges(ctx context.Context, clusterID string) ([]string, error) {
	cctx, cancel := clusterNodesRPCContext(ctx, s.qmCtx, edgeRolloutRPCTimeout)
	defer cancel()
	resp, err := s.qm.ListNodes(cctx, clusterID, "edge", "", nil)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, node := range resp.GetNodes() {
		if node == nil || node.GetClusterId() != clusterID {
			continue
		}
		if status := strings.TrimSpace(node.GetStatus()); status != "" && status != "active" {
			continue
		}
		out = append(out, node.GetNodeId())
	}
	return out, nil
}

func (s *liveEdgeRolloutSource) NodeStatuses(ctx context.Context, clusterID string) ([]*foghorncontrolpb.NodeUpdateStatus, error) {
	fh, ok := s.foghorns[clusterID]
	if !ok {
		var err error
		fh, err = clusterNodesFoghornClient(ctx, s.resolver, s.fhCtx, clusterID)
		if err != nil {
			return nil, err
		}
		s.foghorns[clusterID] = fh
	}
	cctx, cancel := clusterNodesRPCContext(ctx, s.fhCtx, edgeRolloutRPCTimeout)
	defer cancel()
	resp, err := fh.ListNodeUpdateStatus(cctx, clusterID)
	if err != nil {
		return nil, err
	}
	return resp.GetNodes(), nil
}

func (s *liveEdgeRolloutSource) Completion(ctx context.Context, clusterID string, nodeIDs []string, exp edgeRolloutExpectation) (*foghorncontrolpb.GetClusterUpdateCompletionResponse, error) {
	fh, ok := s.foghorns[clusterID]
	if !ok {
		var err error
		fh, err = clusterNodesFoghornClient(ctx, s.resolver, s.fhCtx, clusterID)
		if err != nil {
			return nil, err
		}
		s.foghorns[clusterID] = fh
	}
	req := &foghorncontrolpb.GetClusterUpdateCompletionRequest{ClusterId: clusterID, NodeIds: nodeIDs, TargetRelease: exp.TargetRelease}
	for component, version := range exp.Components {
		req.Components = append(req.Components, &foghorncontrolpb.NodeComponentVersion{Component: component, Version: version})
	}
	cctx, cancel := clusterNodesRPCContext(ctx, s.fhCtx, edgeRolloutRPCTimeout)
	defer cancel()
	return fh.GetClusterUpdateCompletion(cctx, req)
}

// openEdgeRolloutSource connects the rollout check for a manifest-selected
// cluster: Quartermaster as edge release target sync reaches it, and Foghorn
// through the lifecycle resolver.
func openEdgeRolloutSource(cmd *cobra.Command, rc *resolvedCluster) (*liveEdgeRolloutSource, func(), error) {
	qm, qmCtx, qmCleanup, err := edgeReleaseQMClientForGitOpsSync(cmd, rc, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("connect Quartermaster: %w", err)
	}
	fhCtx, resolver, fhCleanup, err := clusterLifecycleAccess(cmd)
	if err != nil {
		_ = qm.Close()
		qmCleanup()
		return nil, nil, fmt.Errorf("resolve Foghorn access: %w", err)
	}
	src := &liveEdgeRolloutSource{qm: qm, qmCtx: qmCtx, fhCtx: fhCtx, resolver: resolver, foghorns: map[string]*fhclient.GRPCClient{}}
	return src, func() {
		src.Close()
		fhCleanup()
		_ = qm.Close()
		qmCleanup()
	}, nil
}

func newClusterEdgesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "edges",
		Short: "Inspect the cluster's edge fleet",
	}
	rollout := &cobra.Command{
		Use:   "rollout",
		Short: "Inspect edge release rollouts",
	}
	rollout.AddCommand(newClusterEdgesRolloutStatusCmd())
	rollout.AddCommand(newClusterEdgesRolloutRetryCmd())
	cmd.AddCommand(rollout)
	return cmd
}

func newClusterEdgesRolloutStatusCmd() *cobra.Command {
	var clusterID string
	var evidence bool
	var wait time.Duration
	var interval time.Duration
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show whether every edge runs its cluster's release target",
		Long: `Compare each edge node's reported component versions with its cluster's
edge release target and print one line per node: converged, not converged,
failed (with the reconciler's last error), or not connected to Foghorn (with
the phase and deadline of a saved update).

With --wait, poll until every edge converges, a node fails, or the wait
passes. Exits non-zero only when a node's update failed.`,
		Example: `  frameworks cluster edges rollout status
  frameworks cluster edges rollout status --cluster-id media-eu --wait 15m`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			rc, err := resolveClusterManifestForOutput(cmd, output == "json" || evidence)
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			clusterIDs := rc.Manifest.AllClusterIDs()
			if id := strings.TrimSpace(clusterID); id != "" {
				clusterIDs = []string{id}
			}
			src, cleanup, err := openEdgeRolloutSource(cmd, rc)
			if err != nil {
				return err
			}
			defer cleanup()
			if output == "json" || evidence {
				outcome := waitEdgeRollout(cmd.Context(), cmd.ErrOrStderr(), src, clusterIDs, wait, interval)
				if evidence {
					observeEdgeArtifacts(cmd.Context(), cmd, rc, &outcome)
				}
				return reportEdgeRolloutJSON(cmd.OutOrStdout(), outcome)
			}
			outcome := waitEdgeRollout(cmd.Context(), cmd.OutOrStdout(), src, clusterIDs, wait, interval)
			return reportEdgeRollout(cmd.OutOrStdout(), outcome, wait)
		},
	}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "only this cluster (defaults to every manifest cluster)")
	cmd.Flags().BoolVar(&evidence, "evidence", false, "Emit JSON and inspect running artifacts on SSH-accessible managed edges")
	cmd.Flags().DurationVar(&wait, "wait", 0, "poll until converged, a node fails, or this long passes (0 reads once)")
	cmd.Flags().DurationVar(&interval, "interval", edgeRolloutPollInterval, "poll interval with --wait")
	return cmd
}
