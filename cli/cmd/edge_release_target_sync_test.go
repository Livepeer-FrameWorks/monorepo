package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	fhpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	controlpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	qmpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	syncOldRelease = "v0.0.1"
	syncNewRelease = "v0.0.2"
)

// releaseTargetStore is a Quartermaster that keeps its release catalog and
// targets in memory. After every change it resolves each unpaused target the
// way Foghorn does and records the release its edges would start.
type releaseTargetStore struct {
	qmpb.UnimplementedClusterServiceServer

	mu       sync.Mutex
	now      time.Time
	releases []*qmpb.EdgeRelease
	targets  map[string]*qmpb.ClusterReleaseTarget
	started  map[string]bool
	writes   []string
	// before and after run around "publish", "get <cluster>" and "set
	// <cluster>". An error from before stops the call; an error from after
	// hides a call that took effect.
	before, after func(step string) error
	// oldServer makes the store ignore the conditional field, as a
	// Quartermaster without it does.
	oldServer bool
	// attempts are the saves that reached a target. bothFields is true once a
	// save set both of its fields.
	attempts   []*qmpb.SetClusterReleaseTargetRequest
	bothFields bool
	// listReply answers ListClusterReleaseTargets when set.
	listReply func() (*qmpb.ListClusterReleaseTargetsResponse, error)
	// logins are the authorization headers of the list requests.
	logins []string
	fleet  *edgeFleet
}

func (s *releaseTargetStore) ListClusterReleaseTargets(ctx context.Context, _ *qmpb.ListClusterReleaseTargetsRequest) (*qmpb.ListClusterReleaseTargetsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	md, _ := metadata.FromIncomingContext(ctx)
	s.logins = append(s.logins, md.Get("authorization")...)
	if s.listReply != nil {
		return s.listReply()
	}
	resp := &qmpb.ListClusterReleaseTargetsResponse{}
	for _, target := range s.targets {
		resp.Targets = append(resp.Targets, proto.Clone(target).(*qmpb.ClusterReleaseTarget))
	}
	return resp, nil
}

func (s *releaseTargetStore) tick() *timestamppb.Timestamp {
	s.now = s.now.Add(time.Microsecond)
	return timestamppb.New(s.now)
}

func (s *releaseTargetStore) list(channel, version string) []*qmpb.EdgeRelease {
	var out []*qmpb.EdgeRelease
	for _, release := range s.releases {
		if release.GetChannel() == channel && (version == "" || release.GetVersion() == version) {
			out = append(out, release)
		}
	}
	slices.SortFunc(out, func(a, b *qmpb.EdgeRelease) int {
		return b.GetPublishedAt().AsTime().Compare(a.GetPublishedAt().AsTime())
	})
	return out
}

func (s *releaseTargetStore) observe() {
	for cluster, target := range s.targets {
		if target.GetPaused() {
			continue
		}
		if releases := s.list(target.GetChannel(), target.GetTargetVersion()); len(releases) > 0 {
			s.started[cluster+" "+releases[0].GetVersion()] = true
		}
	}
}

func (s *releaseTargetStore) put(target *qmpb.ClusterReleaseTarget) *qmpb.ClusterReleaseTarget {
	saved := proto.Clone(target).(*qmpb.ClusterReleaseTarget)
	saved.UpdatedAt = s.tick()
	s.targets[saved.GetClusterId()] = saved
	s.observe()
	return proto.Clone(saved).(*qmpb.ClusterReleaseTarget)
}

func (s *releaseTargetStore) publish(version string, publishedAt *timestamppb.Timestamp) *qmpb.EdgeRelease {
	now := s.tick()
	if publishedAt == nil {
		publishedAt = now
	}
	s.releases = slices.DeleteFunc(s.releases, func(r *qmpb.EdgeRelease) bool { return r.GetVersion() == version })
	channel := "stable"
	if strings.Contains(version, "-rc") {
		channel = "rc"
	}
	release := &qmpb.EdgeRelease{Channel: channel, Version: version, PublishedAt: publishedAt}
	s.releases = append(s.releases, release)
	s.observe()
	return release
}

// run calls change between the before and after hooks. The hooks run without
// the lock, so they can act as another client.
func (s *releaseTargetStore) run(step string, change func() error) error {
	if s.before != nil {
		if err := s.before(step); err != nil {
			return err
		}
	}
	s.mu.Lock()
	err := change()
	s.mu.Unlock()
	if err == nil && s.after != nil {
		err = s.after(step)
	}
	return err
}

func (s *releaseTargetStore) ListEdgeReleases(_ context.Context, req *qmpb.ListEdgeReleasesRequest) (*qmpb.ListEdgeReleasesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &qmpb.ListEdgeReleasesResponse{Releases: s.list(req.GetChannel(), req.GetVersion())}, nil
}

func (s *releaseTargetStore) UpsertEdgeRelease(_ context.Context, req *qmpb.UpsertEdgeReleaseRequest) (*qmpb.EdgeReleaseResponse, error) {
	resp := &qmpb.EdgeReleaseResponse{}
	err := s.run("publish", func() error {
		s.writes = append(s.writes, "publish")
		resp.Release = s.publish(req.GetRelease().GetVersion(), req.GetRelease().GetPublishedAt())
		return nil
	})
	return resp, err
}

func (s *releaseTargetStore) GetClusterReleaseTarget(_ context.Context, req *qmpb.GetClusterReleaseTargetRequest) (*qmpb.ClusterReleaseTargetResponse, error) {
	resp := &qmpb.ClusterReleaseTargetResponse{}
	err := s.run("get "+req.GetClusterId(), func() error {
		target, ok := s.targets[req.GetClusterId()]
		if !ok {
			return status.Error(codes.NotFound, "cluster release target not found")
		}
		resp.Target = proto.Clone(target).(*qmpb.ClusterReleaseTarget)
		return nil
	})
	return resp, err
}

func (s *releaseTargetStore) SetClusterReleaseTarget(_ context.Context, req *qmpb.SetClusterReleaseTargetRequest) (*qmpb.ClusterReleaseTargetResponse, error) {
	resp := &qmpb.ClusterReleaseTargetResponse{}
	target, conditional := req.GetTarget(), req.GetConditional()
	s.as(func() {
		s.bothFields = s.bothFields || target != nil && conditional != nil || req.GetUnpause() != nil && (target != nil || conditional != nil)
		if s.oldServer {
			conditional = nil
		}
	})
	if unpause := req.GetUnpause(); unpause != nil && !s.oldServer {
		// Unlike Quartermaster, this does not check checked_cluster_ids, so the
		// tests see what the command refuses by itself.
		err := s.run("set "+unpause.GetClusterId(), func() error {
			s.attempts = append(s.attempts, proto.Clone(req).(*qmpb.SetClusterReleaseTargetRequest))
			for _, expected := range unpause.GetExpected() {
				if !proto.Equal(s.targets[expected.GetClusterId()], expected) {
					return status.Error(codes.FailedPrecondition, "cluster release target changed; read it again")
				}
			}
			s.writes = append(s.writes, "unpause "+unpause.GetClusterId())
			next := proto.Clone(s.targets[unpause.GetClusterId()]).(*qmpb.ClusterReleaseTarget)
			next.Paused = false
			resp.Target = s.put(next)
			return nil
		})
		return resp, err
	}
	if conditional != nil {
		target = conditional.GetTarget()
	}
	if target.GetClusterId() == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster target required")
	}
	err := s.run("set "+target.GetClusterId(), func() error {
		s.attempts = append(s.attempts, proto.Clone(req).(*qmpb.SetClusterReleaseTargetRequest))
		if len(s.list(target.GetChannel(), target.GetTargetVersion())) == 0 {
			return status.Error(codes.InvalidArgument, "edge release is not published")
		}
		stored, exists := s.targets[target.GetClusterId()]
		if conditional != nil && (exists != (conditional.GetExpected() != nil) || exists && !proto.Equal(stored, conditional.GetExpected())) {
			if exists && sameReleaseTarget(stored, target) {
				resp.Target = proto.Clone(stored).(*qmpb.ClusterReleaseTarget)
				return nil
			}
			return status.Error(codes.FailedPrecondition, "cluster release target changed; read it again")
		}
		s.writes = append(s.writes, "set "+target.GetClusterId())
		resp.Target = s.put(target)
		return nil
	})
	return resp, err
}

// as applies another client's change.
func (s *releaseTargetStore) as(change func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change()
}

func (s *releaseTargetStore) describe(cluster string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	target, ok := s.targets[cluster]
	if !ok {
		return "none"
	}
	return fmt.Sprintf("%s/%s paused=%t plan=%s", target.GetChannel(), target.GetTargetVersion(), target.GetPaused(), target.GetRolloutPlanJson())
}

func (s *releaseTargetStore) startedRelease(version string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for start := range s.started {
		if strings.HasSuffix(start, " "+version) {
			out = append(out, start)
		}
	}
	slices.Sort(out)
	return out
}

// edgeFleet is Quartermaster's list of edges and Foghorn's status of them.
type edgeFleet struct {
	qmpb.UnimplementedNodeServiceServer
	fhpb.UnimplementedNodeControlServiceServer

	mu       sync.Mutex
	nodes    []*qmpb.InfrastructureNode
	statuses []*controlpb.NodeUpdateStatus
	// nodesErr and statusErr answer a read when set. nodesErr answers only the
	// second page when pageErr is true.
	nodesErr, statusErr error
	pageErr             bool
	// inactive makes every cluster inactive, which hides its edges.
	inactive bool
	// onStatus runs at the start of every status read.
	onStatus func()
}

func healthyEdge(cluster string) (*qmpb.InfrastructureNode, *controlpb.NodeUpdateStatus) {
	name := "edge-" + cluster
	return &qmpb.InfrastructureNode{NodeId: name, ClusterId: cluster, NodeType: "edge", Status: "active"},
		&controlpb.NodeUpdateStatus{NodeId: name, ClusterId: cluster, Phase: "idle", TargetRelease: "stable:" + syncOldRelease,
			OperationalMode: "normal", Connected: true, AutomaticUpdates: true,
			ComponentVersions: []*controlpb.NodeComponentVersion{{Component: "mist", Version: "mist-" + syncOldRelease}}}
}

// ListNodes returns one edge per page.
func (e *edgeFleet) ListNodes(_ context.Context, req *qmpb.ListNodesRequest) (*qmpb.ListNodesResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	after := req.GetPagination().GetAfter()
	if e.nodesErr != nil && (!e.pageErr || after != "") {
		return nil, e.nodesErr
	}
	var nodes []*qmpb.InfrastructureNode
	for _, node := range e.nodes {
		if node.GetClusterId() == req.GetClusterId() && !e.inactive {
			nodes = append(nodes, node)
		}
	}
	start := 0
	for i, node := range nodes {
		if node.GetNodeId() == after {
			start = i + 1
		}
	}
	end := min(start+1, len(nodes))
	resp := &qmpb.ListNodesResponse{Nodes: nodes[start:end], Pagination: &commonpb.CursorPaginationResponse{
		HasNextPage: end < len(nodes), TotalCount: int32(len(nodes))}}
	if end > start {
		resp.Pagination.EndCursor = proto.String(nodes[end-1].GetNodeId())
	}
	return resp, nil
}

func (e *edgeFleet) ListNodeUpdateStatus(_ context.Context, req *controlpb.ListNodeUpdateStatusRequest) (*controlpb.ListNodeUpdateStatusResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.onStatus != nil {
		e.onStatus()
	}
	resp := &controlpb.ListNodeUpdateStatusResponse{}
	for _, node := range e.statuses {
		if node.GetClusterId() == req.GetClusterId() {
			resp.Nodes = append(resp.Nodes, node)
		}
	}
	return resp, e.statusErr
}

func (s *releaseTargetStore) GetCluster(_ context.Context, req *qmpb.GetClusterRequest) (*qmpb.ClusterResponse, error) {
	s.fleet.mu.Lock()
	defer s.fleet.mu.Unlock()
	return &qmpb.ClusterResponse{Cluster: &qmpb.InfrastructureCluster{ClusterId: req.GetClusterId(), IsActive: !s.fleet.inactive}}, nil
}

type releaseTargetSyncFixture struct {
	*releaseTargetStore
	cmd          *cobra.Command
	rc           *resolvedCluster
	manifestPath string
	// stdin is what the operator types.
	stdin string
}

func stableTarget(cluster, version, plan string, paused bool) *qmpb.ClusterReleaseTarget {
	return &qmpb.ClusterReleaseTarget{ClusterId: cluster, Channel: "stable", TargetVersion: version, RolloutPlanJson: plan, Paused: paused}
}

// newReleaseTargetSyncFixture gives the commands a saved platform context, a
// local release repository and a Quartermaster that has syncOldRelease
// published. Its manifest has the clusters media-eu and media-us.
func newReleaseTargetSyncFixture(t *testing.T, targets ...*qmpb.ClusterReleaseTarget) *releaseTargetSyncFixture {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	for _, key := range []string{"FRAMEWORKS_MANIFEST", "FRAMEWORKS_GITOPS_DIR", "FRAMEWORKS_GITHUB_REPO"} {
		t.Setenv(key, "")
	}
	fwcfg.SetRuntimeOverrides(fwcfg.RuntimeOverrides{})

	store := &releaseTargetStore{
		now:     time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
		targets: map[string]*qmpb.ClusterReleaseTarget{},
		started: map[string]bool{},
		fleet:   &edgeFleet{},
	}
	for _, cluster := range []string{"media-eu", "media-us"} {
		node, edge := healthyEdge(cluster)
		store.fleet.nodes = append(store.fleet.nodes, node)
		store.fleet.statuses = append(store.fleet.statuses, edge)
	}
	store.publish(syncOldRelease, nil)
	for _, target := range targets {
		store.put(target)
	}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	qmpb.RegisterClusterServiceServer(server, store)
	qmpb.RegisterNodeServiceServer(server, store.fleet)
	fhpb.RegisterNodeControlServiceServer(server, store.fleet)
	t.Cleanup(server.Stop)
	go func() { _ = server.Serve(listener) }()

	repo := t.TempDir()
	write := func(path, body string) string {
		t.Helper()
		path = filepath.Join(repo, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, version := range []string{syncOldRelease, syncNewRelease} {
		write("releases/"+version+".yaml", syncReleaseManifest(version, nil))
	}
	write("channels/stable.yaml", "platform_version: "+syncNewRelease+"\nmanifest: releases/"+syncNewRelease+".yaml\n")
	write("clusters/test/secrets.env", "SERVICE_TOKEN=test-token\n")
	manifestPath := write("clusters/test/cluster.yaml", `version: "1"
type: cluster
profile: production
hosts:
  core-1:
    external_ip: 203.0.113.10
    user: root
env_files:
  - secrets.env
clusters:
  media-eu:
    name: Media EU
    type: edge
  media-us:
    name: Media US
    type: edge
`)
	endpoints := fwcfg.DefaultEndpoints()
	endpoints.QuartermasterGRPCAddr = listener.Addr().String()
	endpoints.FoghornGRPCAddr = listener.Addr().String()
	if err := fwcfg.Save(fwcfg.Config{
		Current: "test",
		Contexts: map[string]fwcfg.Context{"test": {
			Name: "test", Persona: fwcfg.PersonaPlatform, ClusterID: "media-eu", Endpoints: endpoints,
			Gitops: &fwcfg.Gitops{Source: fwcfg.GitopsManifest, ManifestPath: manifestPath, Cluster: "test"},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetOut(io.Discard)
	return &releaseTargetSyncFixture{
		releaseTargetStore: store,
		cmd:                cmd,
		manifestPath:       manifestPath,
		rc: &resolvedCluster{
			Manifest:     &inventory.Manifest{Clusters: map[string]inventory.ClusterConfig{"media-eu": {}, "media-us": {}}},
			ManifestPath: manifestPath,
			ReleaseRepos: []string{repo},
		},
	}
}

// syncReleaseManifest is a release with services and an edge component.
func syncReleaseManifest(version string, services []gitops.ServiceEntry) string {
	var body strings.Builder
	fmt.Fprintf(&body, "platform_version: %s\nservices:\n", version)
	for _, svc := range services {
		fmt.Fprintf(&body, "  - name: %s\n    service_version: %s\n    image: %s\n    digest: %s\n", svc.Name, svc.ServiceVersion, svc.Image, svc.Digest)
	}
	fmt.Fprintf(&body, `external_dependencies:
  - name: mistserver
    release_tag: mist-%[1]s
    binaries:
      - name: mistserver-linux-amd64-%[1]s.tar.gz
        url: https://example.test/mist-%[1]s.tar.gz
        checksum: sha256:%[2]s
`, version, strings.Repeat("a", 64))
	return body.String()
}

// addRelease adds version to the fixture's release repository.
func (f *releaseTargetSyncFixture) addRelease(t *testing.T, version string, services []gitops.ServiceEntry) {
	t.Helper()
	path := filepath.Join(f.rc.ReleaseRepos[0], "releases", version+".yaml")
	if err := os.WriteFile(path, []byte(syncReleaseManifest(version, services)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *releaseTargetSyncFixture) apply() error {
	return finishReleaseApply(f.cmd, f.rc, "stable", syncNewRelease, syncNewRelease)
}

func (f *releaseTargetSyncFixture) provision(phase orchestrator.Phase, targeted bool) error {
	return syncProvisionedEdgeReleaseTarget(f.cmd, f.rc, &inventory.Manifest{Channel: syncNewRelease}, phase, targeted, nil)
}

func (f *releaseTargetSyncFixture) edgeProvision(selector string, explicit bool) error {
	return syncEdgeManifestReleaseTarget(f.cmd, f.manifestPath, "", selector, explicit)
}

func (f *releaseTargetSyncFixture) want(t *testing.T, cluster, want string) {
	t.Helper()
	if got := f.describe(cluster); got != want {
		t.Errorf("%s target = %s, want %s", cluster, got, want)
	}
}

func (f *releaseTargetSyncFixture) wantNoStart(t *testing.T) {
	t.Helper()
	if started := f.startedRelease(syncNewRelease); len(started) != 0 {
		t.Errorf("edges could start %s: %v", syncNewRelease, started)
	}
}

// Release commands preserve the operator pause and rollout plan when moving targets.
func TestRolloutCommandsKeepTargetsUnpaused(t *testing.T) {
	const plan = `{"max_failed":1}`
	commands := []struct {
		name string
		want string
		run  func(*releaseTargetSyncFixture) error
	}{
		{"release apply", syncNewRelease, (*releaseTargetSyncFixture).apply},
		{"upgrade --all", syncNewRelease, func(f *releaseTargetSyncFixture) error {
			return finishUpgradeAll(f.cmd, f.rc, syncNewRelease, 1)
		}},
		{"provision", syncNewRelease, func(f *releaseTargetSyncFixture) error { return f.provision(orchestrator.PhaseAll, false) }},
		{"provision --only applications", syncNewRelease, func(f *releaseTargetSyncFixture) error {
			return f.provision(orchestrator.PhaseApplications, false)
		}},
		{"edge provision --version", syncNewRelease, func(f *releaseTargetSyncFixture) error {
			return f.edgeProvision(syncNewRelease, true)
		}},
		{"edge provision --version stable", "", func(f *releaseTargetSyncFixture) error {
			return f.edgeProvision("stable", true)
		}},
	}
	for _, command := range commands {
		for _, tc := range []struct{ name, version string }{
			{"pinned", syncOldRelease}, {"follows the channel", ""},
		} {
			t.Run(command.name+"/"+tc.name, func(t *testing.T) {
				f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", tc.version, plan, false))
				if err := command.run(f); err != nil {
					t.Fatal(err)
				}
				f.want(t, "media-eu", fmt.Sprintf("stable/%s paused=false plan=%s", command.want, plan))
				f.want(t, "media-us", fmt.Sprintf("stable/%s paused=false plan={}", command.want))
				if started := f.startedRelease(syncNewRelease); len(started) == 0 && command.want == syncNewRelease {
					t.Error("edges did not start the new release")
				}
			})
		}
	}

	t.Run("edge provision follows the channel", func(t *testing.T) {
		f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", plan, false), stableTarget("media-us", syncOldRelease, "{}", false))
		if err := f.edgeProvision("stable", false); err != nil {
			t.Fatal(err)
		}
		f.want(t, "media-eu", "stable/ paused=false plan="+plan)
		f.want(t, "media-us", "stable/"+syncOldRelease+" paused=false plan={}")
		if started := f.startedRelease(syncNewRelease); len(started) == 0 {
			t.Error("follower did not start the published release")
		}
	})
}

func TestTargetedProvisionLeavesTargetsAlone(t *testing.T) {
	f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", syncOldRelease, "{}", false))
	if err := f.provision(orchestrator.PhaseAll, true); err != nil {
		t.Fatal(err)
	}
	if err := f.provision(orchestrator.PhaseInfrastructure, false); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Errorf("writes = %v, want none", f.writes)
	}
}

// A rerun preserves changes made by an operator after the first apply.
func TestRerunKeepsOperatorChanges(t *testing.T) {
	f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", syncOldRelease, "{}", false), stableTarget("media-us", syncOldRelease, "{}", false))
	if err := f.apply(); err != nil {
		t.Fatal(err)
	}
	f.as(func() { f.put(stableTarget("media-eu", syncNewRelease, `{"batch_size":1}`, false)) })
	if err := f.apply(); err != nil {
		t.Fatal(err)
	}
	f.want(t, "media-eu", "stable/"+syncNewRelease+` paused=false plan={"batch_size":1}`)
	f.want(t, "media-us", "stable/"+syncNewRelease+" paused=false plan={}")
}

func TestTargetAtTheReleaseKeepsItsPause(t *testing.T) {
	for _, version := range []string{syncNewRelease, ""} {
		t.Run("version "+version, func(t *testing.T) {
			f := newReleaseTargetSyncFixture(t)
			f.as(func() {
				f.publish(syncNewRelease, nil)
				f.put(stableTarget("media-eu", version, "{}", false))
				f.put(stableTarget("media-us", version, "{}", true))
			})
			if err := f.apply(); err != nil {
				t.Fatal(err)
			}
			f.want(t, "media-eu", "stable/"+syncNewRelease+" paused=false plan={}")
			f.want(t, "media-us", "stable/"+syncNewRelease+" paused=true plan={}")
		})
	}
}

// An interrupted sync leaves targets on the old release or moved; a rerun finishes.
func TestInterruptedSyncRerunFinishesTheMove(t *testing.T) {
	killed := status.Error(codes.Internal, "killed")
	for _, version := range []string{syncOldRelease, ""} {
		steps := 0
		for stop := 0; ; stop++ {
			f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", version, "{}", false), stableTarget("media-us", version, "{}", false))
			calls := 0
			f.after = func(string) error {
				calls++
				if calls > stop {
					return killed
				}
				return nil
			}
			err := f.apply()
			for _, cluster := range []string{"media-eu", "media-us"} {
				f.as(func() {
					target := f.targets[cluster]
					if target.GetTargetVersion() != "" && target.GetTargetVersion() != syncOldRelease && target.GetTargetVersion() != syncNewRelease {
						t.Errorf("interrupted %s target points to %q", cluster, target.GetTargetVersion())
					}
				})
			}
			if err == nil {
				break
			}
			steps++
			f.after = nil
			if err := f.apply(); err != nil {
				t.Fatalf("rerun after step %d: %v", stop, err)
			}
			for _, cluster := range []string{"media-eu", "media-us"} {
				f.want(t, cluster, "stable/"+syncNewRelease+" paused=false plan={}")
			}
			if started := f.startedRelease(syncNewRelease); len(started) == 0 {
				t.Error("rerun did not start edges")
			}
		}
		if steps < 4 {
			t.Errorf("version %q: stopped after %d steps, want at least 4", version, steps)
		}
	}
}

// A sync never overwrites a target that changed after it was read, whichever
// save it is at, and never creates one over another client's.
func TestSyncDoesNotOverwriteANewerTarget(t *testing.T) {
	newer := stableTarget("media-eu", syncOldRelease, `{"batch_size":1}`, true)
	for _, tc := range []struct {
		name, at string
		existing *qmpb.ClusterReleaseTarget
	}{
		{"pinned", "publish", stableTarget("media-eu", syncOldRelease, "{}", false)},
		{"follower, before it is paused", "set media-eu", stableTarget("media-eu", "", "{}", false)},
		{"follower, after it is paused", "publish", stableTarget("media-eu", "", "{}", false)},
		{"missing", "set media-eu", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var targets []*qmpb.ClusterReleaseTarget
			if tc.existing != nil {
				targets = append(targets, tc.existing)
			}
			f := newReleaseTargetSyncFixture(t, targets...)
			changed := false
			f.before = func(step string) error {
				if step == tc.at && !changed {
					changed = true
					f.as(func() { f.put(newer) })
				}
				return nil
			}
			if err := f.apply(); err == nil || !strings.Contains(err.Error(), "target changed; read it again") {
				t.Errorf("apply = %v, want target changed; read it again", err)
			}
			f.want(t, "media-eu", "stable/"+syncOldRelease+` paused=true plan={"batch_size":1}`)
			f.wantNoStart(t)
		})
	}
}

// Every sync's save is conditional. A retry after a lost reply succeeds, and
// does not undo a change made in between.
func TestSyncRetriesAfterALostReply(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change bool
	}{{"unchanged", false}, {"plan changed in between", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", syncOldRelease, "{}", false))
			lost := false
			f.after = func(step string) error {
				if step != "set media-eu" || lost {
					return nil
				}
				lost = true
				if tc.change {
					f.as(func() { f.put(stableTarget("media-eu", syncNewRelease, `{"batch_size":1}`, false)) })
				}
				return status.Error(codes.Unavailable, "reply lost")
			}
			err := f.apply()
			if tc.change {
				if err == nil || !strings.Contains(err.Error(), "target changed; read it again") {
					t.Errorf("apply = %v, want target changed; read it again", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			plan := "{}"
			if tc.change {
				plan = `{"batch_size":1}`
			}
			f.want(t, "media-eu", fmt.Sprintf("stable/%s paused=false plan=%s", syncNewRelease, plan))
			for _, attempt := range f.attempts {
				if attempt.GetConditional() == nil || attempt.GetTarget() != nil {
					t.Errorf("save = %v, want only the conditional field", attempt)
				}
			}
			if !lost || f.bothFields {
				t.Errorf("reply lost = %t, both fields set = %t", lost, f.bothFields)
			}
		})
	}
}

// A Quartermaster without conditional saves refuses them, and the sync does
// not save another way. The first attempt can have been saved by a newer
// replica, so the error does not say that nothing was saved.
func TestSyncStopsAtAServerWithoutConditionalSaves(t *testing.T) {
	const refusal = "does not support conditional saves"
	for _, version := range []string{syncOldRelease, ""} {
		f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", version, "{}", false))
		f.oldServer = true
		err := f.apply()
		if err == nil || !strings.Contains(err.Error(), refusal) || !strings.Contains(err.Error(), "read the target again") {
			t.Errorf("apply from %q = %v, want an error with %q", version, err, refusal)
		}
		f.want(t, "media-eu", fmt.Sprintf("stable/%s paused=false plan={}", version))
		if slices.Contains(f.writes, "set media-eu") || version == "" && len(f.writes) != 0 {
			t.Errorf("writes from %q = %v, want no save, and no publish while a follower is unpaused", version, f.writes)
		}
		f.wantNoStart(t)
	}

	t.Run("after the reply of a newer replica was lost", func(t *testing.T) {
		f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", syncOldRelease, "{}", false))
		f.after = func(step string) error {
			if step == "set media-eu" {
				f.as(func() { f.oldServer = true })
				return status.Error(codes.Unavailable, "reply lost")
			}
			return nil
		}
		err := f.apply()
		if err == nil || !strings.Contains(err.Error(), "read the target again") || strings.Contains(err.Error(), "nothing was saved") {
			t.Errorf("apply = %v, want it to say that the target must be read again", err)
		}
		f.want(t, "media-eu", "stable/"+syncNewRelease+" paused=false plan={}")
	})
}

// A target that an operator paused before the upgrade stays paused, at every
// step and at the end.
func TestApplyKeepsPausedTargetsPaused(t *testing.T) {
	for _, version := range []string{syncOldRelease, "", syncNewRelease} {
		f := newReleaseTargetSyncFixture(t)
		f.as(func() {
			if version == syncNewRelease {
				f.publish(syncNewRelease, nil)
			}
			f.put(stableTarget("media-eu", version, `{"max_failed":1}`, true))
			f.put(stableTarget("media-us", version, "{}", true))
		})
		check := func(string) error {
			f.as(func() {
				for cluster, target := range f.targets {
					if !target.GetPaused() {
						t.Errorf("from %q: %s is unpaused", version, cluster)
					}
				}
			})
			return nil
		}
		f.before, f.after = check, check
		if err := f.apply(); err != nil {
			t.Fatal(err)
		}
		f.want(t, "media-eu", "stable/"+syncNewRelease+` paused=true plan={"max_failed":1}`)
		f.want(t, "media-us", "stable/"+syncNewRelease+" paused=true plan={}")
		if len(f.started) != 0 {
			t.Errorf("from %q: edges could start %v", version, f.started)
		}
	}
}

// A target that follows the channel is pinned to its current release before
// publishing, so unpausing it there does not start the new one.
func TestUnpausingDuringSyncDoesNotStartTheRelease(t *testing.T) {
	f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", "{}", false))
	f.before = func(step string) error {
		if step == "publish" {
			f.as(func() {
				target := proto.Clone(f.targets["media-eu"]).(*qmpb.ClusterReleaseTarget)
				target.Paused = false
				f.put(target)
			})
		}
		return nil
	}
	f.after = func(step string) error {
		if step == "publish" {
			return status.Error(codes.Internal, "killed")
		}
		return nil
	}
	if err := f.apply(); err == nil {
		t.Fatal("apply finished, want it stopped after publishing")
	}
	f.want(t, "media-eu", "stable/"+syncOldRelease+" paused=false plan={}")
	f.wantNoStart(t)
}

// A rerun publishes the release again at its first time, so it does not move a
// target back from a release that became the newest during the rerun.
func TestRepublishingDoesNotReplaceANewerRelease(t *testing.T) {
	const newest = "v0.0.3"
	f := newReleaseTargetSyncFixture(t)
	f.as(func() {
		f.publish(syncNewRelease, nil)
		f.put(stableTarget("media-eu", "", "{}", false))
	})
	f.before = func(step string) error {
		if step == "publish" {
			f.as(func() { f.publish(newest, nil) })
		}
		return nil
	}
	if err := f.edgeProvision("stable", false); err != nil {
		t.Fatal(err)
	}
	if head := f.list("stable", "")[0].GetVersion(); head != newest {
		t.Errorf("newest release = %s, want %s", head, newest)
	}
}

// The operator's sync preserves pauses when it moves or creates targets.
func TestTargetSyncKeepsTargetsUnpaused(t *testing.T) {
	for _, selector := range []struct{ name, version string }{{syncNewRelease, syncNewRelease}, {"stable", ""}} {
		for _, from := range []string{syncOldRelease, ""} {
			t.Run(selector.name+" from "+from, func(t *testing.T) {
				f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", from, `{"max_failed":1}`, false))
				if err := syncClusterEdgeReleaseTargetFromGitOps(f.cmd, f.rc, selector.name, nil); err != nil {
					t.Fatal(err)
				}
				f.want(t, "media-eu", "stable/"+selector.version+` paused=false plan={"max_failed":1}`)
				f.want(t, "media-us", "stable/"+selector.version+" paused=false plan={}")
			})
		}
		for _, paused := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s again, paused=%t", selector.name, paused), func(t *testing.T) {
				f := newReleaseTargetSyncFixture(t)
				f.as(func() {
					f.publish(syncNewRelease, nil)
					f.put(stableTarget("media-eu", selector.version, "{}", paused))
				})
				if err := syncClusterEdgeReleaseTargetFromGitOps(f.cmd, f.rc, selector.name, nil); err != nil {
					t.Fatal(err)
				}
				f.want(t, "media-eu", fmt.Sprintf("stable/%s paused=%t plan={}", selector.version, paused))
			})
		}
	}
}

// The whole `release apply` reads, publishes and saves targets only after
// every other step. If a step fails, or in a dry run, it does none of them.
func TestReleaseApplySetsTargetsLast(t *testing.T) {
	const release = "v0.3.11"
	stopped := errors.New("stopped")
	before := []string{"migrate:expand", "upgrades", "placements", "assignments", "migrate:postdeploy"}
	targets := []string{"get media-eu", "get media-us", "publish", "set media-eu", "set media-us"}
	for _, stopAt := range append([]string{"", "dry run"}, before...) {
		t.Run("stops at "+stopAt, func(t *testing.T) {
			h := &releaseApplyHarness{}
			h.install(t)
			origMigrate, origUpgrades, origPlacements := releaseRunMigrateFn, releaseRunUpgradesFn, releaseReconcilePlacementsFn
			origAssignments, origBootstrap := releaseReconcileAssignmentsFn, releasePrepareQuartermasterBootstrapFn
			t.Cleanup(func() {
				releaseRunMigrateFn, releaseRunUpgradesFn, releaseReconcilePlacementsFn = origMigrate, origUpgrades, origPlacements
				releaseReconcileAssignmentsFn, releasePrepareQuartermasterBootstrapFn = origAssignments, origBootstrap
			})
			installFakeSQLClient(t, "f", `{}`)
			f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", syncOldRelease, `{"max_failed":1}`, false))
			f.addRelease(t, release, nil)
			var steps []string
			step := func(name string) error {
				f.as(func() { steps = append(steps, name) })
				if name == stopAt {
					return stopped
				}
				return nil
			}
			f.before = step
			releasePrepareQuartermasterBootstrapFn = func(*cobra.Command, *resolvedCluster, *ssh.Pool, string) (func(context.Context, bool) error, error) {
				return nil, nil
			}
			releaseRunMigrateFn = func(_ *cobra.Command, _ *resolvedCluster, _ bool, phase string, _ bool, _ string, _, _ bool) error {
				return step("migrate:" + phase)
			}
			releaseRunUpgradesFn = func(*cobra.Command, *resolvedCluster, *reconcileEnv, []ReleaseTransition, []string, string, releaseApplyOptions) (map[string]struct{}, error) {
				return map[string]struct{}{}, step("upgrades")
			}
			releaseReconcilePlacementsFn = func(context.Context, *cobra.Command, *resolvedCluster, map[string]struct{}, bool) error {
				return step("placements")
			}
			releaseReconcileAssignmentsFn = func(context.Context, *cobra.Command, *resolvedCluster, bool) error {
				return step("assignments")
			}

			cmd := newClusterReleaseApplyCmd()
			out := rollbackCommand(cmd)
			if err := cmd.Flags().Set(unsafeCLIFloorFlag, "true"); err != nil {
				t.Fatal(err)
			}
			rc := &resolvedCluster{Manifest: postExpandReportManifest(), ManifestPath: f.manifestPath, ReleaseRepos: f.rc.ReleaseRepos}
			rc.Manifest.Clusters = f.rc.Manifest.Clusters
			err := runReleaseApply(cmd, rc, releaseApplyOptions{version: release, yes: true, dryRun: stopAt == "dry run"})

			want := before
			if at := slices.Index(before, stopAt); at >= 0 {
				want = before[:at+1]
				if !errors.Is(err, stopped) {
					t.Errorf("release apply = %v, want it stopped at %s", err, stopAt)
				}
			} else if err != nil {
				t.Fatalf("release apply: %v\n%s", err, out)
			}
			if stopAt == "" {
				want = append(slices.Clone(before), targets...)
			}
			if !slices.Equal(steps, want) {
				t.Errorf("steps = %v, want %v", steps, want)
			}
			if stopAt == "" {
				f.want(t, "media-eu", "stable/"+release+` paused=false plan={"max_failed":1}`)
				f.want(t, "media-us", "stable/"+release+" paused=false plan={}")
			} else {
				f.want(t, "media-eu", "stable/"+syncOldRelease+` paused=false plan={"max_failed":1}`)
			}
			if stopAt == "" {
				if started := f.startedRelease(release); len(started) == 0 {
					t.Errorf("edges did not start %s", release)
				}
			}
		})
	}
}

// The whole `upgrade --all` deploys every replica before it reads, publishes
// or saves anything. A failed service or a dry run leaves the targets alone.
func TestUpgradeAllSetsTargetsLast(t *testing.T) {
	const release = "v0.3.17-rc1"
	for _, tc := range []struct {
		name           string
		dryRun, failed bool
	}{{"success", false, false}, {"dry run", true, false}, {"failed service", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			fleet := installRollbackHarness(t, map[string]string{"quartermaster@core-1": "v0.3.16", "quartermaster@core-2": "v0.3.16"})
			clusterRuntimeDataFn = func(context.Context, *inventory.Manifest, map[string]string, string, string) (map[string]any, error) {
				return map[string]any{"service_token": "service-token", "system_tenant_id": "system-tenant"}, nil
			}
			if tc.failed {
				taskProvisioner = func(string, *ssh.Pool) (provisioner.Provisioner, error) {
					return nil, errors.New("deploy failed")
				}
			}
			f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", syncOldRelease, `{"max_failed":1}`, false))
			f.addRelease(t, release, rollbackRelease(release).Services)
			manifest := rollbackManifest()
			manifest.Services = map[string]inventory.ServiceConfig{"quartermaster": manifest.Services["quartermaster"]}
			rc := rollbackCluster(t, manifest, release)
			rc.ManifestPath, rc.ReleaseRepos = f.manifestPath, f.rc.ReleaseRepos

			var steps []string
			var deployed []string
			f.before = func(step string) error {
				fleet.mu.Lock()
				defer fleet.mu.Unlock()
				f.as(func() {
					if len(steps) == 0 {
						deployed = slices.Clone(fleet.deploys)
					}
					steps = append(steps, step)
				})
				return nil
			}
			cmd := newClusterUpgradeCmd()
			out := rollbackCommand(cmd)
			err := runUpgradeAll(cmd, rc, release, tc.dryRun, false, true, false, true, true)
			if tc.failed != (err != nil) {
				t.Fatalf("upgrade --all = %v\n%s", err, out)
			}
			if tc.dryRun || tc.failed {
				if len(steps) != 0 || len(f.writes) != 0 {
					t.Errorf("target steps = %v, writes = %v, want none", steps, f.writes)
				}
				f.want(t, "media-eu", "stable/"+syncOldRelease+` paused=false plan={"max_failed":1}`)
				return
			}
			slices.Sort(deployed)
			if want := []string{"quartermaster@core-1=" + release, "quartermaster@core-2=" + release}; !slices.Equal(deployed, want) {
				t.Errorf("deployed before the first target step = %v, want %v", deployed, want)
			}
			if want := []string{"get core", "get media-eu", "get media-us", "publish", "set core", "set media-eu", "set media-us"}; !slices.Equal(steps, want) {
				t.Errorf("target steps = %v, want %v", steps, want)
			}
			f.want(t, "media-eu", "rc/"+release+` paused=false plan={"max_failed":1}`)
			f.want(t, "media-us", "rc/"+release+" paused=false plan={}")
			if started := f.startedRelease(release); len(started) == 0 {
				t.Errorf("edges did not start %s", release)
			}
		})
	}
}

type unclearEdgeCase struct {
	name   string
	change func(*edgeFleet)
	want   string
}

// unclearEdges are the states of media-eu in which an update can be running or
// its state is not known. Its edge reports the versions it should have.
func unclearEdges() []unclearEdgeCase {
	edge := func(change func(*controlpb.NodeUpdateStatus)) func(*edgeFleet) {
		return func(e *edgeFleet) { change(e.statuses[0]) }
	}
	var cases []unclearEdgeCase
	for _, phase := range []string{"cordoning", "draining", "drained", "updating", "updating_restore", "warming", "warming_restore", "failed", "some_new_phase"} {
		for _, release := range []string{"stable:" + syncOldRelease, "rc:v9.9.9-rc1", ""} {
			cases = append(cases, unclearEdgeCase{phase + " for " + release, edge(func(s *controlpb.NodeUpdateStatus) { s.Phase, s.TargetRelease = phase, release }), phase})
		}
	}
	// Only these exact statuses say that an edge was removed.
	for _, nodeStatus := range []string{"active", "offline", "maintenance", "", "Evicted", " retired", "some_new_status"} {
		cases = append(cases, unclearEdgeCase{fmt.Sprintf("status %q and missing from Foghorn", nodeStatus), func(e *edgeFleet) {
			e.nodes[0].Status, e.statuses = nodeStatus, e.statuses[1:]
		}, "not in Foghorn's status"})
	}
	for _, removed := range []string{"retired", "evicted"} {
		for name, change := range map[string]func(*controlpb.NodeUpdateStatus){
			"healthy":      func(*controlpb.NodeUpdateStatus) {},
			"disconnected": func(s *controlpb.NodeUpdateStatus) { s.Connected = false },
			"updating":     func(s *controlpb.NodeUpdateStatus) { s.Phase = "updating" },
			"failed":       func(s *controlpb.NodeUpdateStatus) { s.Phase = "failed" },
		} {
			cases = append(cases, unclearEdgeCase{removed + " but reported as " + name, func(e *edgeFleet) {
				e.nodes[0].Status = removed
				change(e.statuses[0])
			}, "is " + removed + " in Quartermaster, but Foghorn still reports it"})
		}
	}
	failed := status.Error(codes.Internal, "read failed")
	return append(cases, []unclearEdgeCase{
		{"drained mode", edge(func(s *controlpb.NodeUpdateStatus) { s.OperationalMode = "draining" }), "draining"},
		{"fenced", edge(func(s *controlpb.NodeUpdateStatus) { s.OperationalMode = "maintenance" }), "maintenance"},
		{"no mode", edge(func(s *controlpb.NodeUpdateStatus) { s.OperationalMode = "" }), "mode"},
		{"disconnected", edge(func(s *controlpb.NodeUpdateStatus) { s.Connected = false }), "not connected"},
		{"no versions", edge(func(s *controlpb.NodeUpdateStatus) { s.ComponentVersions = nil }), "no component versions"},
		{"half a saved state", edge(func(s *controlpb.NodeUpdateStatus) { s.Phase = "" }), "incomplete"},
		{"removed edge, and Foghorn cannot be read", func(e *edgeFleet) {
			e.nodes[0].Status, e.statuses, e.statusErr = "evicted", e.statuses[1:], failed
		}, "read failed"},
		{"removed edge beside a missing one", func(e *edgeFleet) {
			node, _ := healthyEdge("media-eu")
			node.NodeId, node.Status = "edge-removed", "evicted"
			e.nodes, e.statuses = append(e.nodes, node), e.statuses[1:]
		}, "edge edge-media-eu (active in Quartermaster) is not in Foghorn's status"},
		{"missing on a later page", func(e *edgeFleet) {
			node, _ := healthyEdge("media-eu")
			node.NodeId = "edge-second-page"
			e.nodes = append(e.nodes, node)
		}, "edge-second-page"},
		{"not enrolled", func(e *edgeFleet) {
			_, unknown := healthyEdge("media-eu")
			unknown.NodeId = "edge-unknown"
			e.statuses = append(e.statuses, unknown)
		}, "edge-unknown"},
		{"reported twice", func(e *edgeFleet) { e.statuses = append(e.statuses, e.statuses[0]) }, "twice"},
		{"Foghorn cannot be read", func(e *edgeFleet) { e.statusErr = failed }, "read failed"},
		{"edges cannot be read", func(e *edgeFleet) { e.nodesErr = failed }, "read failed"},
		{"later page cannot be read", func(e *edgeFleet) {
			node, edge := healthyEdge("media-eu")
			node.NodeId, edge.NodeId = "edge-second-page", "edge-second-page"
			e.nodes, e.statuses = append(e.nodes, node), append(e.statuses, edge)
			e.nodesErr, e.pageErr = failed, true
		}, "read failed"},
		{"inactive cluster", func(e *edgeFleet) { e.inactive = true }, "not active"},
	}...)
}

// A rollout command reads every affected cluster before its first write, and
// does nothing when an update can be running there.
func TestRolloutCommandsRefuseUnclearEdges(t *testing.T) {
	for _, tc := range unclearEdges() {
		for _, version := range []string{syncOldRelease, ""} {
			t.Run(fmt.Sprintf("%s, version %q", tc.name, version), func(t *testing.T) {
				f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", version, "{}", false), stableTarget("media-us", version, "{}", false))
				tc.change(f.fleet)
				err := f.apply()
				if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "media-eu") {
					t.Errorf("apply = %v, want it to name media-eu and %q", err, tc.want)
				}
				if len(f.writes) != 0 || len(f.attempts) != 0 {
					t.Errorf("writes = %v, want none", f.writes)
				}
			})
		}
	}

	commands := map[string]func(*releaseTargetSyncFixture) error{
		"upgrade --all": func(f *releaseTargetSyncFixture) error { return finishUpgradeAll(f.cmd, f.rc, syncNewRelease, 1) },
		"provision":     func(f *releaseTargetSyncFixture) error { return f.provision(orchestrator.PhaseAll, false) },
		"edge provision --version": func(f *releaseTargetSyncFixture) error {
			return f.edgeProvision(syncNewRelease, true)
		},
		"target sync": func(f *releaseTargetSyncFixture) error {
			return syncClusterEdgeReleaseTargetFromGitOps(f.cmd, f.rc, syncNewRelease, nil)
		},
	}
	for name, run := range commands {
		t.Run(name, func(t *testing.T) {
			f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", syncOldRelease, "{}", false))
			f.fleet.statuses[1].Phase = "failed"
			if err := run(f); err == nil || !strings.Contains(err.Error(), "media-us") || len(f.writes) != 0 {
				t.Errorf("%v with writes %v, want a refusal that names media-us and no writes", err, f.writes)
			}
		})
	}

	// Nothing is paused or moved here, so the state of the edges does not matter.
	t.Run("targets that already have the release", func(t *testing.T) {
		f := newReleaseTargetSyncFixture(t)
		f.as(func() {
			f.publish(syncNewRelease, nil)
			f.put(stableTarget("media-eu", syncNewRelease, "{}", false))
			f.put(stableTarget("media-us", syncNewRelease, "{}", true))
		})
		f.fleet.statuses[0].Phase = "updating"
		if err := f.apply(); err != nil || !slices.Equal(f.writes, []string{"publish"}) {
			t.Errorf("apply = %v with writes %v, want only the publish", err, f.writes)
		}
	})

	// Foghorn saves a state before it sends an update, so an edge without one
	// has none that this Foghorn's database knows of. A cluster without edges
	// may have no Foghorn.
	t.Run("edge without a saved state, cluster without edges", func(t *testing.T) {
		f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", syncOldRelease, "{}", false))
		f.fleet.statuses[0].Phase, f.fleet.statuses[0].TargetRelease = "", ""
		f.fleet.nodes, f.fleet.statuses = f.fleet.nodes[:1], f.fleet.statuses[:1]
		if err := f.apply(); err != nil {
			t.Error(err)
		}
	})
}

// A sync that stops says that the services were already changed, what it did
// to the targets, and which ones an earlier command had paused or moved.
func TestStoppedSyncSaysWhatChanged(t *testing.T) {
	commands := map[string]struct {
		run  func(*releaseTargetSyncFixture) error
		want string
	}{
		"release apply": {(*releaseTargetSyncFixture).apply, "the services were already upgraded"},
		"upgrade --all": {func(f *releaseTargetSyncFixture) error { return finishUpgradeAll(f.cmd, f.rc, syncNewRelease, 1) }, "the services were already upgraded"},
		"provision":     {func(f *releaseTargetSyncFixture) error { return f.provision(orchestrator.PhaseAll, false) }, "the services were already provisioned"},
	}
	for name, command := range commands {
		t.Run(name+" stops at the check", func(t *testing.T) {
			f := newReleaseTargetSyncFixture(t)
			f.as(func() {
				f.publish(syncNewRelease, nil)
				f.put(stableTarget("media-eu", syncNewRelease, "{}", false))
				f.put(stableTarget("media-us", syncOldRelease, "{}", true))
			})
			f.fleet.statuses[1].Phase = "failed"
			err := command.run(f)
			if err == nil {
				t.Fatal("the command did not stop")
			}
			for _, want := range []string{command.want, "this run did not publish, pin or move anything", "already on the release before this run: media-eu", "already paused before this run: media-us"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error has no %q: %v", want, err)
				}
			}
			if len(f.writes) != 0 {
				t.Errorf("writes = %v, want none", f.writes)
			}
		})
	}

	for _, tc := range []struct {
		name, version, failAt string
		lost                  bool
		want                  []string
	}{
		{"second pin before the publish", "", "set media-us", false, []string{"pinned before publish by this run: media-eu", "not published by this run", "moved by this run: none"}},
		{"publish", "", "publish", false, []string{"pinned before publish by this run: media-eu, media-us", "may have been published by this run", "moved by this run: none"}},
		{"second final save", syncOldRelease, "set media-us", false, []string{"pinned before publish by this run: none", "published by this run", "moved by this run: media-eu"}},
		{"reply of the second final save", syncOldRelease, "set media-us", true, []string{"moved by this run: media-eu", "media-us can have been saved"}},
	} {
		t.Run("stops at the "+tc.name, func(t *testing.T) {
			f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", tc.version, "{}", false), stableTarget("media-us", tc.version, "{}", false))
			stop := func(step string) error {
				if step == tc.failAt {
					return status.Error(codes.Internal, "stopped")
				}
				return nil
			}
			if tc.lost {
				f.after = stop
			} else {
				f.before = stop
			}
			err := f.apply()
			if err == nil {
				t.Fatal("the command did not stop")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error has no %q: %v", want, err)
				}
			}
		})
	}
}

// The output always says what the status check found, apart from what happened
// to the target, also when the target was already paused or its save failed.
func TestTargetPauseReportsItsEdgeCheck(t *testing.T) {
	unclear := func(f *releaseTargetSyncFixture) { f.fleet.statuses[0].Phase = "updating" }
	failSave := func(f *releaseTargetSyncFixture) {
		f.before = func(step string) error {
			if step == "set media-eu" {
				return status.Error(codes.Internal, "save failed")
			}
			return nil
		}
	}
	loseReply := func(f *releaseTargetSyncFixture) {
		f.after = func(step string) error {
			if step == "set media-eu" {
				return status.Error(codes.Internal, "reply lost")
			}
			return nil
		}
	}
	unpauseAfter := func(f *releaseTargetSyncFixture) {
		f.after = func(step string) error {
			if step == "set media-eu" {
				f.as(func() { f.put(stableTarget("media-eu", "", "{}", false)) })
			}
			return nil
		}
	}
	const flag = "--accept-update-may-get-stuck"
	for _, tc := range []struct {
		name          string
		paused, noRow bool
		setup         []func(*releaseTargetSyncFixture)
		stdin         string
		args          []string
		check, result string
		ok            bool
		text          string
	}{
		{name: "clear", check: "clear", result: "paused", ok: true, text: "edge check: clear"},
		{name: "clear, already paused", paused: true, check: "clear", result: "already_paused", ok: true, text: "edge check: clear"},
		{name: "unclear", setup: []func(*releaseTargetSyncFixture){unclear}, check: "unclear", result: "not_confirmed", text: "edge check: unclear, not confirmed"},
		{name: "unclear, already paused", paused: true, setup: []func(*releaseTargetSyncFixture){unclear}, check: "unclear", result: "already_paused", text: "edge check: unclear, not confirmed"},
		{name: "typed confirmation", setup: []func(*releaseTargetSyncFixture){unclear}, stdin: "media-eu\n", check: "unclear_confirmed", result: "paused", ok: true, text: "edge check: unclear, confirmed by the operator"},
		{name: "flag", setup: []func(*releaseTargetSyncFixture){unclear}, args: []string{flag}, check: "unclear_confirmed", result: "paused", ok: true, text: "edge check: unclear, confirmed by the operator"},
		{name: "flag, already paused", paused: true, setup: []func(*releaseTargetSyncFixture){unclear}, args: []string{flag}, check: "unclear_confirmed", result: "already_paused", ok: true, text: "edge check: unclear, confirmed by the operator"},
		{name: "flag, but clear", args: []string{flag}, check: "clear", result: "paused", ok: true, text: "edge check: clear"},
		{name: "clear, save failed", setup: []func(*releaseTargetSyncFixture){failSave}, check: "clear", result: "unconfirmed", text: "edge check: clear"},
		{name: "clear, reply lost", setup: []func(*releaseTargetSyncFixture){loseReply}, check: "clear", result: "unconfirmed", text: "edge check: clear"},
		{name: "clear, unpaused after the save", setup: []func(*releaseTargetSyncFixture){unpauseAfter}, check: "clear", result: "changed", text: "edge check: clear"},
		{name: "confirmed, save failed", setup: []func(*releaseTargetSyncFixture){unclear, failSave}, args: []string{flag}, check: "unclear_confirmed", result: "unconfirmed", text: "edge check: unclear, confirmed by the operator"},
		{name: "no target", noRow: true, check: "not_checked", result: "no_target", text: "edge check: not checked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(jsonOutput bool) (string, error) {
				var targets []*qmpb.ClusterReleaseTarget
				if !tc.noRow {
					targets = append(targets, stableTarget("media-eu", "", "{}", tc.paused))
				}
				f := newReleaseTargetSyncFixture(t, targets...)
				for _, setup := range tc.setup {
					setup(f)
				}
				f.stdin = tc.stdin
				return f.targetCommand(t, jsonOutput, append([]string{"pause", "--cluster-id", "media-eu"}, tc.args...)...)
			}
			raw, err := run(true)
			var got pauseResult
			if jsonErr := json.Unmarshal([]byte(raw), &got); jsonErr != nil {
				t.Fatalf("%v:\n%s", jsonErr, raw)
			}
			if got.EdgeCheck != tc.check || got.Result != tc.result || (err == nil) != tc.ok {
				t.Errorf("edge_check=%q result=%q error=%v, want %q, %q and success=%t", got.EdgeCheck, got.Result, err, tc.check, tc.result, tc.ok)
			}
			if strings.HasPrefix(tc.check, "unclear") != (len(got.UnclearEdges) > 0) {
				t.Errorf("edge_check=%q with reasons %v", got.EdgeCheck, got.UnclearEdges)
			}
			text, err := run(false)
			if !strings.Contains(text, tc.text+"\n") || (err == nil) != tc.ok {
				t.Errorf("text has no line %q, error %v:\n%s", tc.text, err, text)
			}
			if tc.result == "unconfirmed" && strings.Contains(text, "result=paused") {
				t.Errorf("an unconfirmed save looks like a pause:\n%s", text)
			}
		})
	}
}

// A removed edge that Foghorn does not report cannot block a rollout. The
// command names it, and says that this proves nothing about its machine.
func TestRemovedEdgesAreSkipped(t *testing.T) {
	for _, removed := range []string{"retired", "evicted"} {
		for _, only := range []bool{false, true} {
			f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", "{}", false))
			if only {
				f.fleet.nodes[0].Status, f.fleet.statuses = removed, f.fleet.statuses[1:]
			} else {
				node, _ := healthyEdge("media-eu")
				node.NodeId, node.Status = "edge-media-eu", removed
				f.fleet.nodes[0].NodeId, f.fleet.statuses[0].NodeId = "edge-healthy", "edge-healthy"
				f.fleet.nodes = append(f.fleet.nodes, node)
			}
			wanted := []string{"edge-media-eu", removed + " in Quartermaster", "does not prove that its machine or earlier updates have stopped"}

			got, err := f.pause(t)
			if err != nil || got.Result != "paused" || len(got.UnclearEdges) != 0 || len(got.SkippedEdges) != 1 {
				t.Errorf("%s, only edge %t: pause = %+v, %v", removed, only, got, err)
			}
			for _, text := range wanted {
				if !strings.Contains(strings.Join(got.SkippedEdges, "\n"), text) {
					t.Errorf("skipped edges have no %q: %v", text, got.SkippedEdges)
				}
			}

			var out bytes.Buffer
			f.cmd.SetOut(&out)
			if err := f.apply(); err != nil {
				t.Errorf("%s, only edge %t: apply = %v", removed, only, err)
			}
			for _, text := range wanted {
				if !strings.Contains(out.String(), text) {
					t.Errorf("output has no %q:\n%s", text, out.String())
				}
			}
		}
	}
}

// A planned rollout starts with `target pause` for every target, so it checks
// the edges of a target that is already paused as well. It saves nothing, and
// fails unless the operator accepts what it found.
func TestTargetPauseChecksAPausedTarget(t *testing.T) {
	for _, tc := range unclearEdges() {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", "{}", true))
			tc.change(f.fleet)
			// Nothing is saved, so there is nothing to confirm.
			f.stdin = "media-eu\n"
			got, err := f.pause(t)
			if err == nil || got.Result != "already_paused" || !strings.Contains(err.Error(), "already paused") ||
				!strings.Contains(strings.Join(got.UnclearEdges, "\n"), tc.want) {
				t.Errorf("pause = %+v, %v, want an error with %q", got, err, tc.want)
			}
			if stdout, err := f.targetCommand(t, true, "pause", "--cluster-id", "media-eu", "--accept-update-may-get-stuck"); err != nil || !strings.Contains(stdout, tc.want) {
				t.Errorf("pause with the flag = %v:\n%s", err, stdout)
			}
			if len(f.attempts) != 0 || len(f.writes) != 0 {
				t.Errorf("writes = %v, want none", f.writes)
			}
		})
	}
	t.Run("nothing found", func(t *testing.T) {
		f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", "{}", true))
		if got, err := f.pause(t); err != nil || got.Result != "already_paused" || !strings.Contains(got.UpdateCheck, "does not prove") {
			t.Errorf("pause = %+v, %v", got, err)
		}
	})
}

// `target pause` is also for emergencies, so it warns about an update that can
// be running, and pauses once the operator confirms that it can get stuck.
func TestTargetPauseNeedsConfirmationForUnclearEdges(t *testing.T) {
	for _, tc := range unclearEdges() {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", "{}", false))
			tc.change(f.fleet)
			got, err := f.pause(t)
			if err == nil || !strings.Contains(err.Error(), "--accept-update-may-get-stuck") || got.Result != "not_confirmed" || len(f.attempts) != 0 {
				t.Errorf("pause = %+v, %v with %d saves, want no save without confirmation", got, err, len(f.attempts))
			}
			if !strings.Contains(strings.Join(got.UnclearEdges, "\n"), tc.want) {
				t.Errorf("unclear edges = %v, want %q", got.UnclearEdges, tc.want)
			}

			stdout, err := f.targetCommand(t, true, "pause", "--cluster-id", "media-eu", "--accept-update-may-get-stuck")
			if err != nil || !strings.Contains(stdout, `"result": "paused"`) || !strings.Contains(stdout, "can get stuck") {
				t.Errorf("pause with the flag = %v:\n%s", err, stdout)
			}
			f.want(t, "media-eu", "stable/ paused=true plan={}")
			if !slices.Equal(f.writes, []string{"set media-eu"}) {
				t.Errorf("writes = %v, want one save", f.writes)
			}
		})
	}

	for _, tc := range []struct{ name, typed, result string }{
		{"typed", "media-eu\n", "paused"},
		{"another cluster", "media-us\n", "not_confirmed"},
		{"yes", "yes\n", "not_confirmed"},
		{"no newline", "media-eu", "not_confirmed"},
		{"nothing", "", "not_confirmed"},
	} {
		t.Run("confirmation: "+tc.name, func(t *testing.T) {
			f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", "{}", false))
			f.fleet.statuses[0].Phase = "updating"
			f.stdin = tc.typed
			got, err := f.pause(t)
			if got.Result != tc.result || (err == nil) != (tc.result == "paused") || (len(f.attempts) == 1) != (tc.result == "paused") {
				t.Errorf("pause = %+v, %v with %d saves, want %s", got, err, len(f.attempts), tc.result)
			}
		})
	}

	t.Run("the target changes during the confirmation", func(t *testing.T) {
		f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", "{}", false))
		f.fleet.statuses[0].Phase = "updating"
		f.fleet.onStatus = func() {
			f.as(func() { f.put(stableTarget("media-eu", syncOldRelease, "{}", false)) })
		}
		f.stdin = "media-eu\n"
		if got, err := f.pause(t); err == nil || got.Result != "changed" || len(f.attempts) != 0 {
			t.Errorf("pause = %+v, %v with %d saves, want a refusal", got, err, len(f.attempts))
		}
	})

	t.Run("nothing found", func(t *testing.T) {
		f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", "{}", false))
		got, err := f.pause(t)
		if err != nil || got.Result != "paused" || len(got.UnclearEdges) != 0 || !strings.Contains(got.UpdateCheck, "does not prove") {
			t.Errorf("pause = %+v, %v, want it to say that this proves nothing", got, err)
		}
	})
}

// pauseResult is the JSON output of `cluster releases target pause`.
type pauseResult struct {
	Result  string   `json:"result"`
	Warning string   `json:"warning"`
	Changes []string `json:"changes"`
	// UpdateCheck says what the status check found and cannot prove.
	UpdateCheck  string   `json:"update_check"`
	UnclearEdges []string `json:"unclear_edges"`
	SkippedEdges []string `json:"skipped_edges"`
	// EdgeCheck is not_checked, clear, unclear or unclear_confirmed.
	EdgeCheck string `json:"edge_check"`
	Now       *struct {
		Version     string          `json:"pinned_version"`
		Paused      bool            `json:"paused"`
		RolloutPlan json.RawMessage `json:"rollout_plan"`
	} `json:"now"`
}

// pause pauses media-eu's target with JSON output.
func (f *releaseTargetSyncFixture) pause(t *testing.T) (pauseResult, error) {
	t.Helper()
	stdout, err := f.targetCommand(t, true, "pause", "--cluster-id", "media-eu")
	var got pauseResult
	if jsonErr := json.Unmarshal([]byte(stdout), &got); jsonErr != nil {
		t.Fatalf("stdout is not one JSON document: %v (command error: %v)\n%s", jsonErr, err, stdout)
	}
	return got, err
}

// The pause changes nothing but the pause, sends the plan as it was read, and
// uses the one save that every Quartermaster supports. The login is a
// platform context's, which can publish.
func TestTargetPauseChangesOnlyThePause(t *testing.T) {
	for _, oldServer := range []bool{false, true} {
		for _, target := range []*qmpb.ClusterReleaseTarget{
			stableTarget("media-eu", "", "{}", false),
			stableTarget("media-eu", syncOldRelease, `{"max_failed": 1, "error_abort": true}`, false),
			stableTarget("media-eu", syncOldRelease, `{"later": {"steps": [1, 2.5, -3, 9007199254740992, null], "name": "a<b"}}`, false),
			{ClusterId: "media-eu", Channel: "rc", RolloutPlanJson: "{}"},
		} {
			t.Run(fmt.Sprintf("old=%t %s %q %s", oldServer, target.GetChannel(), target.GetTargetVersion(), target.GetRolloutPlanJson()), func(t *testing.T) {
				other := stableTarget("customer", "", "{}", false)
				f := newReleaseTargetSyncFixture(t, target, other)
				f.as(func() { f.publish("v0.0.1-rc1", nil); f.oldServer = oldServer })
				releases := len(f.releases)
				got, err := f.pause(t)
				if err != nil || got.Result != "paused" || got.Now == nil || !got.Now.Paused {
					t.Fatalf("pause = %+v, %v", got, err)
				}
				f.want(t, "media-eu", fmt.Sprintf("%s/%s paused=true plan=%s", target.GetChannel(), target.GetTargetVersion(), target.GetRolloutPlanJson()))
				f.want(t, "customer", "stable/ paused=false plan={}")
				if !slices.Equal(f.writes, []string{"set media-eu"}) || len(f.releases) != releases {
					t.Errorf("writes = %v and %d releases, want one save and no publish", f.writes, len(f.releases))
				}
				want := proto.Clone(target).(*qmpb.ClusterReleaseTarget)
				want.Paused = true
				if len(f.attempts) != 1 || !proto.Equal(f.attempts[0], &qmpb.SetClusterReleaseTargetRequest{Target: want}) {
					t.Errorf("saves = %v, want one of %v", f.attempts, want)
				}
				for _, text := range []string{"each Foghorn", "already read", "does not cancel", "drained or fenced", "cannot detect", "other target changes"} {
					if !strings.Contains(got.Warning, text) {
						t.Errorf("warning has no %q: %s", text, got.Warning)
					}
				}
			})
		}
	}
}

func TestTargetPauseWritesNothingWithoutNeed(t *testing.T) {
	t.Run("already paused", func(t *testing.T) {
		f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", syncOldRelease, "{}", true))
		got, err := f.pause(t)
		if err != nil || got.Result != "already_paused" || len(f.attempts) != 0 {
			t.Errorf("pause = %+v, %v with %d saves", got, err, len(f.attempts))
		}
		if text, err := f.targetCommand(t, false, "pause", "--cluster-id", "media-eu"); err != nil || !strings.Contains(text, "already paused") {
			t.Errorf("text = %v:\n%s", err, text)
		}
	})
	t.Run("no target", func(t *testing.T) {
		f := newReleaseTargetSyncFixture(t)
		got, err := f.pause(t)
		if err == nil || !strings.Contains(err.Error(), "has no target") || got.Result != "no_target" || len(f.attempts) != 0 || len(f.targets) != 0 {
			t.Errorf("pause = %+v, %v with %d saves and %d targets", got, err, len(f.attempts), len(f.targets))
		}
	})
	// Quartermaster decodes plan numbers as float64 before it saves them.
	for _, plan := range []string{`{"batch_size": 9007199254740993}`, `{"x": 1.10}`, `{"x": [{"y": 1.0}]}`, `[]`} {
		t.Run("plan that a save would change: "+plan, func(t *testing.T) {
			f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", plan, false))
			got, err := f.pause(t)
			if err == nil || !strings.Contains(err.Error(), "rollout plan") || got.Result != "refused" || len(f.attempts) != 0 {
				t.Errorf("pause = %+v, %v with %d saves", got, err, len(f.attempts))
			}
		})
	}
	t.Run("no cluster", func(t *testing.T) {
		f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", "{}", false))
		if _, err := f.targetCommand(t, false, "pause"); err == nil || !strings.Contains(err.Error(), "cluster-id") || len(f.attempts) != 0 {
			t.Errorf("pause = %v with %d saves, want --cluster-id required", err, len(f.attempts))
		}
	})
	t.Run("user context", func(t *testing.T) {
		f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", "{}", false))
		f.useUserContext(t)
		if _, err := f.targetCommand(t, false, "pause", "--cluster-id", "media-eu"); err == nil || !strings.Contains(err.Error(), "platform context") || len(f.attempts) != 0 {
			t.Errorf("pause = %v with %d saves, want a refusal", err, len(f.attempts))
		}
	})
}

func TestTargetPauseReportsChanges(t *testing.T) {
	newer := stableTarget("media-eu", syncOldRelease, `{"batch_size": 1}`, false)
	t.Run("between its two reads", func(t *testing.T) {
		f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", "{}", false))
		reads := 0
		f.before = func(step string) error {
			if step == "get media-eu" {
				if reads++; reads == 2 {
					f.as(func() { f.put(newer) })
				}
			}
			return nil
		}
		got, err := f.pause(t)
		if err == nil || got.Result != "changed" || len(f.attempts) != 0 || len(got.Changes) == 0 {
			t.Errorf("pause = %+v, %v with %d saves, want a refusal before the save", got, err, len(f.attempts))
		}
		f.want(t, "media-eu", "stable/"+syncOldRelease+` paused=false plan={"batch_size": 1}`)
	})

	// Nothing shows this change afterwards. The warning says so.
	t.Run("after its reads, before its save", func(t *testing.T) {
		f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", "{}", false))
		f.before = func(step string) error {
			if step == "set media-eu" {
				f.as(func() { f.put(newer) })
			}
			return nil
		}
		got, err := f.pause(t)
		if err != nil || got.Result != "paused" || !strings.Contains(got.Warning, "cannot detect") {
			t.Errorf("pause = %+v, %v", got, err)
		}
		f.want(t, "media-eu", "stable/ paused=true plan={}")
	})

	for _, tc := range []struct{ name, change string }{
		{"unpaused", "paused"}, {"pinned", "version"}, {"channel", "track"}, {"plan", "rollout plan"}, {"removed", ""},
	} {
		t.Run("after its save: "+tc.name, func(t *testing.T) {
			f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", "{}", false))
			f.after = func(step string) error {
				if step != "set media-eu" {
					return nil
				}
				f.as(func() {
					target := proto.Clone(f.targets["media-eu"]).(*qmpb.ClusterReleaseTarget)
					switch tc.name {
					case "unpaused":
						target.Paused = false
					case "pinned":
						target.TargetVersion = syncOldRelease
					case "channel":
						target.Channel = "rc"
					case "plan":
						target.RolloutPlanJson = `{"batch_size": 1}`
					case "removed":
						delete(f.targets, "media-eu")
						return
					}
					f.put(target)
				})
				return nil
			}
			var after string
			got, err := f.pause(t)
			after = f.describe("media-eu")
			if tc.name == "removed" {
				if err == nil || got.Result != "no_target" || after != "none" {
					t.Errorf("pause = %+v, %v; target %s", got, err, after)
				}
			} else if err == nil || got.Result != "changed" || len(got.Changes) != 1 || !strings.HasPrefix(got.Changes[0], tc.change) {
				t.Errorf("pause = %+v, %v, want only %q changed", got, err, tc.change)
			}
			if len(f.attempts) != 1 {
				t.Errorf("%d saves, want 1: the change must stay", len(f.attempts))
			}
		})
	}
}

// Without an answer to the save, the command says what the target is now or
// that it does not know. It never sends the save again by itself, and never
// says that the target was not saved.
func TestTargetPauseAfterALostReply(t *testing.T) {
	// The shared client sends a request again after these errors.
	for _, lost := range []error{
		status.Error(codes.Unavailable, "connection error: desc = transport: reply lost"),
		status.Error(codes.DeadlineExceeded, "timeout"),
	} {
		for _, tc := range []struct {
			name          string
			saved, unread bool
			want          string
		}{
			{"saved", true, false, "target is now paused"},
			{"not saved yet", false, false, "target is not paused now"},
			{"saved and unreadable", true, true, "target is unknown"},
		} {
			t.Run(status.Code(lost).String()+" "+tc.name, func(t *testing.T) {
				f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", "{}", false))
				sends := 0
				f.before = func(step string) error {
					switch {
					case step == "set media-eu":
						sends++
						if !tc.saved {
							return lost
						}
					case step == "get media-eu" && sends > 0 && tc.unread:
						return status.Error(codes.Internal, "read failed")
					}
					return nil
				}
				f.after = func(step string) error {
					if step == "set media-eu" {
						return lost
					}
					return nil
				}
				got, err := f.pause(t)
				if err == nil || got.Result != "unconfirmed" || sends != 1 {
					t.Fatalf("pause = %+v, %v after %d sends, want an unconfirmed result after 1", got, err, sends)
				}
				for _, text := range []string{tc.want, "can still be saved"} {
					if !strings.Contains(err.Error(), text) {
						t.Errorf("error has no %q: %v", text, err)
					}
				}
				if strings.Contains(err.Error(), "not saved") || tc.unread != (got.Now == nil) {
					t.Errorf("error = %v, now = %+v", err, got.Now)
				}

				// A new run starts from what it reads, so it keeps a newer change.
				f.before, f.after = nil, nil
				f.as(func() { f.put(stableTarget("media-eu", syncOldRelease, `{"batch_size": 1}`, false)) })
				if got, err := f.pause(t); err != nil || got.Result != "paused" {
					t.Errorf("new run = %+v, %v", got, err)
				}
				f.want(t, "media-eu", "stable/"+syncOldRelease+` paused=true plan={"batch_size": 1}`)
			})
		}
	}
}

func TestTargetPauseReportsRefusals(t *testing.T) {
	for _, step := range []string{"get media-eu", "set media-eu"} {
		f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", "{}", false))
		f.before = func(got string) error {
			if got == step {
				return status.Error(codes.PermissionDenied, "cluster owner access required")
			}
			return nil
		}
		if _, err := f.pause(t); status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "owner access required") {
			t.Errorf("refused at %s: %v, want PermissionDenied", step, err)
		}
		f.want(t, "media-eu", "stable/ paused=false plan={}")
	}
}

func (f *releaseTargetSyncFixture) useUserContext(t *testing.T) {
	t.Helper()
	cfg, err := fwcfg.Load()
	if err != nil {
		t.Fatal(err)
	}
	active := cfg.Contexts["test"]
	active.Persona = fwcfg.PersonaUser
	cfg.Contexts["test"] = active
	if err := fwcfg.Save(cfg); err != nil {
		t.Fatal(err)
	}
}

// listTargets runs `cluster releases target list`.
func (f *releaseTargetSyncFixture) listTargets(t *testing.T, jsonOutput bool, args ...string) (string, error) {
	t.Helper()
	return f.targetCommand(t, jsonOutput, append([]string{"list"}, args...)...)
}

// targetCommand runs a `cluster releases target` command and returns what it
// printed on stdout.
func (f *releaseTargetSyncFixture) targetCommand(t *testing.T, jsonOutput bool, args ...string) (string, error) {
	t.Helper()
	format := "text"
	if jsonOutput {
		format = "json"
	}
	// The root command stores --output for the whole package.
	t.Cleanup(func() {
		root := NewRootCmd()
		if err := root.PersistentPreRunE(root, nil); err != nil {
			t.Error(err)
		}
	})
	root := NewRootCmd()
	var stdout bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(io.Discard)
	root.SetIn(strings.NewReader(f.stdin))
	root.SetArgs(append([]string{"--output", format, "cluster", "releases", "target"}, args...))
	err := root.ExecuteContext(t.Context())
	return stdout.String(), err
}

func listedTargets() []*qmpb.ClusterReleaseTarget {
	return []*qmpb.ClusterReleaseTarget{
		stableTarget("media-eu", "", "{}", false),
		{ClusterId: "customer-rc", Channel: "rc", RolloutPlanJson: `{"max_failed":1}`},
		stableTarget("customer-paused", "", "{}", true),
		stableTarget("customer-pinned", syncOldRelease, "{}", false),
		stableTarget("customer-follows", "", "{}", false),
	}
}

type fixedTargetList struct {
	resp *qmpb.ListClusterReleaseTargetsResponse
}

func (f fixedTargetList) ListClusterReleaseTargets(context.Context, *qmpb.ListClusterReleaseTargetsRequest) (*qmpb.ListClusterReleaseTargetsResponse, error) {
	return f.resp, nil
}

func TestTargetListShowsEveryTarget(t *testing.T) {
	f := newReleaseTargetSyncFixture(t, listedTargets()...)
	plain, err := f.listTargets(t, true)
	if err != nil || strings.Contains(plain, "in_manifest") {
		t.Fatalf("list without a manifest = %v:\n%s", err, plain)
	}
	// --manifest also selects the Quartermaster to ask, over SSH, so this reads
	// the same answer with the manifest that the flag would load.
	resp, err := f.ListClusterReleaseTargets(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var document bytes.Buffer
	if err = runReleaseTargetList(t.Context(), &document, fixedTargetList{resp}, f.rc.Manifest, "", true); err != nil {
		t.Fatal(err)
	}
	raw := document.String()
	var got struct {
		Complete           *bool          `json:"complete_confirmed"`
		Total              int            `json:"total"`
		UnpausedFollowing  map[string]int `json:"unpaused_following"`
		ManifestWithoutOne []string       `json:"manifest_clusters_without_target"`
		Targets            []struct {
			ClusterID      string          `json:"cluster_id"`
			Channel        string          `json:"channel"`
			Version        string          `json:"pinned_version"`
			FollowsChannel bool            `json:"follows_channel"`
			Paused         bool            `json:"paused"`
			RolloutPlan    json.RawMessage `json:"rollout_plan"`
			UpdatedAt      time.Time       `json:"updated_at"`
			InManifest     *bool           `json:"in_manifest"`
		} `json:"targets"`
	}
	if err = json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, raw)
	}
	var rows []string
	for _, target := range got.Targets {
		if target.UpdatedAt.IsZero() || target.InManifest == nil {
			t.Fatalf("%s has no update time or manifest state: %s", target.ClusterID, raw)
		}
		rows = append(rows, fmt.Sprintf("%s %s %q follows=%t paused=%t plan=%s manifest=%t", target.ClusterID, target.Channel,
			target.Version, target.FollowsChannel, target.Paused, bytes.Join(bytes.Fields(target.RolloutPlan), nil), *target.InManifest))
	}
	want := []string{
		`customer-follows stable "" follows=true paused=false plan={} manifest=false`,
		`customer-paused stable "" follows=true paused=true plan={} manifest=false`,
		`customer-pinned stable "v0.0.1" follows=false paused=false plan={} manifest=false`,
		`customer-rc rc "" follows=true paused=false plan={"max_failed":1} manifest=false`,
		`media-eu stable "" follows=true paused=false plan={} manifest=true`,
	}
	if !slices.Equal(rows, want) {
		t.Errorf("targets:\n%s\nwant:\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
	if got.Total != 5 || got.UnpausedFollowing["stable"] != 2 || got.UnpausedFollowing["rc"] != 1 {
		t.Errorf("total=%d unpaused following=%v, want 5, stable 2 and rc 1", got.Total, got.UnpausedFollowing)
	}
	if !slices.Equal(got.ManifestWithoutOne, []string{"media-us"}) {
		t.Errorf("manifest clusters without a target = %v, want media-us", got.ManifestWithoutOne)
	}
	if got.Complete == nil || *got.Complete {
		t.Errorf("complete_confirmed = %v, want false", got.Complete)
	}
	if len(f.writes) != 0 {
		t.Errorf("the list wrote %v", f.writes)
	}
	if !slices.Equal(f.logins, []string{"Bearer test-token"}) {
		t.Errorf("logins = %v, want only the service token", f.logins)
	}

	// Filtering hides rows but not the totals, and nothing depends on a manifest.
	text, err := f.listTargets(t, false, "--unpaused-following", "stable")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"cluster=customer-follows ", "cluster=media-eu ", "version=follows-channel", "5 targets",
		"2 unpaused targets follow stable", "1 unpaused target follows rc", "cannot confirm", "no target"} {
		if !strings.Contains(text, want) {
			t.Errorf("output has no %q:\n%s", want, text)
		}
	}
	for _, hidden := range []string{"cluster=customer-paused", "cluster=customer-pinned", "cluster=customer-rc", "in_manifest"} {
		if strings.Contains(text, hidden) {
			t.Errorf("output has %q:\n%s", hidden, text)
		}
	}
}

func TestTargetListWithoutTargets(t *testing.T) {
	f := newReleaseTargetSyncFixture(t)
	text, err := f.listTargets(t, false)
	if err != nil || !strings.Contains(text, "0 targets") || !strings.Contains(text, "cannot confirm") {
		t.Errorf("list = %v:\n%s", err, text)
	}
}

// A list that could be missing targets prints nothing on stdout.
func TestTargetListRefusesIncompleteAnswers(t *testing.T) {
	reply := func(targets ...*qmpb.ClusterReleaseTarget) func() (*qmpb.ListClusterReleaseTargetsResponse, error) {
		return func() (*qmpb.ListClusterReleaseTargetsResponse, error) {
			return &qmpb.ListClusterReleaseTargetsResponse{Targets: targets}, nil
		}
	}
	fail := func(code codes.Code, message string) func() (*qmpb.ListClusterReleaseTargetsResponse, error) {
		return func() (*qmpb.ListClusterReleaseTargetsResponse, error) { return nil, status.Error(code, message) }
	}
	dated := func(change func(*qmpb.ClusterReleaseTarget)) *qmpb.ClusterReleaseTarget {
		target := stableTarget("media-eu", "", "{}", false)
		target.UpdatedAt = timestamppb.Now()
		change(target)
		return target
	}
	same := func(*qmpb.ClusterReleaseTarget) {}
	for _, tc := range []struct {
		name  string
		reply func() (*qmpb.ListClusterReleaseTargetsResponse, error)
		want  string
	}{
		{"login that cannot list every target", fail(codes.InvalidArgument, "cluster_id required"), "cannot list every target"},
		{"no permission", fail(codes.PermissionDenied, "denied"), "cannot list every target"},
		{"no login", fail(codes.Unauthenticated, "authentication required"), "cannot list every target"},
		{"server without the call", fail(codes.Unimplemented, "unknown method"), "does not support"},
		{"read stopped halfway", fail(codes.Internal, "database error: connection reset"), "connection reset"},
		{"empty target", reply(dated(same), nil), "incomplete"},
		{"target without a cluster", reply(dated(func(target *qmpb.ClusterReleaseTarget) { target.ClusterId = " " })), "incomplete"},
		{"target without a channel", reply(dated(func(target *qmpb.ClusterReleaseTarget) { target.Channel = "" })), "incomplete"},
		{"target without a time", reply(dated(func(target *qmpb.ClusterReleaseTarget) { target.UpdatedAt = nil })), "incomplete"},
		{"plan that is not JSON", reply(dated(func(target *qmpb.ClusterReleaseTarget) { target.RolloutPlanJson = "{" })), "incomplete"},
		{"cluster listed twice", reply(dated(same), dated(same)), "twice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseTargetSyncFixture(t)
			f.listReply = tc.reply
			for _, jsonOutput := range []bool{false, true} {
				stdout, err := f.listTargets(t, jsonOutput)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("json=%t: %v, want an error with %q", jsonOutput, err, tc.want)
				}
				if stdout != "" {
					t.Errorf("json=%t printed %q", jsonOutput, stdout)
				}
			}
		})
	}

	t.Run("user context", func(t *testing.T) {
		f := newReleaseTargetSyncFixture(t, listedTargets()...)
		f.useUserContext(t)
		stdout, err := f.listTargets(t, false)
		if err == nil || !strings.Contains(err.Error(), "platform context") || stdout != "" || len(f.logins) != 0 {
			t.Errorf("list = %v, stdout %q, logins %v; want a refusal before any request", err, stdout, f.logins)
		}
	})

	t.Run("unknown channel", func(t *testing.T) {
		f := newReleaseTargetSyncFixture(t)
		if stdout, err := f.listTargets(t, false, "--unpaused-following", "stabel"); err == nil || stdout != "" || len(f.logins) != 0 {
			t.Errorf("list = %v, stdout %q, logins %v; want a refusal before any request", err, stdout, f.logins)
		}
	})
}

// `target get` only reads, also in a platform context that could publish.
func TestTargetGetWritesNothing(t *testing.T) {
	f := newReleaseTargetSyncFixture(t, stableTarget("media-eu", "", "{}", false))
	root := newClusterCmd()
	root.SetOut(io.Discard)
	root.SetArgs([]string{"releases", "target", "get", "--cluster-id", "media-eu"})
	if err := root.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 || len(f.releases) != 1 {
		t.Errorf("target get wrote %v and left %d releases, want no writes and 1 release", f.writes, len(f.releases))
	}
}

// A cluster outside the manifest never gets a target, and an existing one is
// left as it is.
func TestSyncLeavesOtherClustersAlone(t *testing.T) {
	f := newReleaseTargetSyncFixture(t, stableTarget("customer", syncOldRelease, "{}", false))
	if err := f.apply(); err != nil {
		t.Fatal(err)
	}
	f.want(t, "customer", "stable/"+syncOldRelease+" paused=false plan={}")
	if len(f.targets) != 3 {
		t.Errorf("%d targets, want the two manifest clusters and the customer's", len(f.targets))
	}
}

// A release moves a target without pausing it, so its edges update by themselves.
// Only a target that was already paused stays paused.
func TestPlanEdgeReleaseTargetChangeKeepsThePause(t *testing.T) {
	withoutHead := planEdgeReleaseTargetChange("media-eu", stableTarget("media-eu", "", "{}", false), "stable", "", "", "v0.3.17", false)
	if withoutHead.hold != nil || withoutHead.next.GetPaused() {
		t.Error("a follower without an old release should not receive a persistent hold")
	}
	for _, paused := range []bool{false, true} {
		existing := &qmpb.ClusterReleaseTarget{ClusterId: "media-eu", Channel: "stable", TargetVersion: "v0.3.16", Paused: paused}
		change := planEdgeReleaseTargetChange("media-eu", existing, "stable", "v0.3.17", "v0.3.16", "v0.3.17", false)
		if !change.moved || change.next.GetTargetVersion() != "v0.3.17" {
			t.Fatalf("paused=%t: target not moved to v0.3.17: %+v", paused, change.next)
		}
		if change.next.GetPaused() != paused {
			t.Errorf("paused=%t: moved target saved with paused=%t", paused, change.next.GetPaused())
		}
	}
	change := planEdgeReleaseTargetChange("media-new", nil, "stable", "v0.3.17", "v0.3.16", "v0.3.17", false)
	if change.next.GetPaused() {
		t.Error("a new target was created paused")
	}
}
