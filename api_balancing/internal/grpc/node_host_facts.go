package grpc

import (
	"maps"

	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// nodeHostFactsResponse copies the host facts a node reported into the node
// health answer; nil when the node reported none.
func nodeHostFactsResponse(facts *ipcpb.EdgeHostFacts) *foghorncontrolpb.NodeHostFacts {
	if facts == nil {
		return nil
	}
	out := &foghorncontrolpb.NodeHostFacts{
		KernelVersion:                 facts.GetKernelVersion(),
		LandlockAbi:                   facts.GetLandlockAbi(),
		ShmSizeBytes:                  facts.GetShmSizeBytes(),
		MistEnvironmentRead:           facts.GetMistEnvironmentRead(),
		FfmpegPath:                    facts.GetFfmpegPath(),
		MistInstalledControllerSha256: facts.GetMistInstalledControllerSha256(),
		MistRunningControllerSha256:   facts.GetMistRunningControllerSha256(),
		CollectedAtUnix:               facts.GetCollectedAtUnix(),
		MistSandboxEnv:                maps.Clone(facts.GetMistSandboxEnv()),
	}
	if facts.MptcpEnabled != nil {
		v := facts.GetMptcpEnabled()
		out.MptcpEnabled = &v
	}
	if facts.MistNoNewPrivileges != nil {
		v := facts.GetMistNoNewPrivileges()
		out.MistNoNewPrivileges = &v
	}
	if facts.HasEdgeDomain != nil {
		v := facts.GetHasEdgeDomain()
		out.HasEdgeDomain = &v
	}
	return out
}
