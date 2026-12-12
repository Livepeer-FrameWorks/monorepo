package cmd

import (
	"context"
	"strings"
	"sync"
	"time"

	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/ssh"
	"frameworks/cli/pkg/system"
	"github.com/spf13/cobra"
)

type edgeArtifactObservation struct {
	Status  string                                      `json:"status"`
	Image   string                                      `json:"image,omitempty"`
	ImageID string                                      `json:"image_id,omitempty"`
	Native  map[string]detect.NativeArtifactObservation `json:"native,omitempty"`
}

func observeEdgeArtifacts(ctx context.Context, cmd *cobra.Command, rc *resolvedCluster, outcome *edgeRolloutOutcome) {
	managed := map[string]diagnoseHost{}
	for _, target := range diagnoseHostTargets(cmd.ErrOrStderr(), rc, "") {
		if target.Edge {
			managed[target.Name] = target
		}
	}
	pool := ssh.NewPool(15*time.Second, stringFlag(cmd, "ssh-key").Value)
	defer pool.Close()
	var group sync.WaitGroup
	sem := make(chan struct{}, hostInventoryParallelism)
	for i := range outcome.Clusters {
		for j := range outcome.Clusters[i].Nodes {
			node := &outcome.Clusters[i].Nodes[j]
			target, ok := managed[node.NodeID]
			if !ok || (target.Host.Cluster != "" && target.Host.Cluster != node.ClusterID) {
				node.Artifacts = &edgeArtifactObservation{Status: "no managed SSH target"}
				continue
			}
			group.Go(func() {
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					node.Artifacts = &edgeArtifactObservation{Status: "inspection incomplete"}
					return
				}
				probeCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
				defer cancel()
				node.Artifacts = probeEdgeArtifacts(probeCtx, pool, target)
			})
		}
	}
	group.Wait()
}

func probeEdgeArtifacts(ctx context.Context, pool *ssh.Pool, target diagnoseHost) *edgeArtifactObservation {
	observed := &edgeArtifactObservation{Status: "running artifact unknown"}
	if target.EdgeMode == "container" {
		runner, err := getRunner(target.Host, pool)
		if err != nil {
			return observed
		}
		command := system.DockerCommand("inspect --type container --format '{{.State.Running}} {{.Config.Image}} {{.Image}}' frameworks-edge")
		if result, err := runner.Run(ctx, command); err == nil && result != nil {
			fields := strings.Fields(result.Stdout)
			if len(fields) == 3 && fields[0] == "true" && strings.HasPrefix(fields[2], "sha256:") {
				observed.Status, observed.Image, observed.ImageID = "observed", fields[1], fields[2]
			}
		}
		return observed
	}
	probe := detect.NewDetector(pool, target.Host)
	native := map[string]detect.NativeArtifactObservation{}
	for _, name := range []string{"helmsman", "mistserver", "caddy"} {
		if artifact, err := probe.ObserveNativeArtifact(ctx, name); err == nil && artifact.ExecutableSHA256 != "" {
			native[name] = artifact
		}
	}
	observed.Native = native
	switch len(native) {
	case 3:
		observed.Status = "observed"
	case 1, 2:
		observed.Status = "partially observed"
	}
	return observed
}
