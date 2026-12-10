package triggers

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	meteringpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/metering_contract"
)

// Transcoding is included on every tier without an allowance, so the allowance
// state never moves a stream off Livepeer.
func TestEveryTierKeepsLivepeerTranscodingWhateverItsAllowance(t *testing.T) {
	for _, tc := range []struct {
		name       string
		allowances []*meteringpb.MeterAllowance
	}{
		{"free within allowance", []*meteringpb.MeterAllowance{{Meter: "delivered_minutes", IsFreeTier: true}}},
		{"free past allowance", []*meteringpb.MeterAllowance{{Meter: "delivered_minutes", IsFreeTier: true, Exhausted: true}}},
		{"free past a processing allowance", []*meteringpb.MeterAllowance{{Meter: "media_seconds", IsFreeTier: true, Exhausted: true}}},
		{"paid past included quantity", []*meteringpb.MeterAllowance{{Meter: "delivered_minutes", Exhausted: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disc := newFakeGatewayDiscoverer(map[string][]string{"platform-cluster": {"gw.platform.example.com"}})
			p := newGatewayProcessor(t, disc, "platform-cluster")
			p.ManagedStreamMaterializer().PopulateStreamContext(&commodorepb.ResolveStreamContextResponse{
				Admitted:      true,
				StreamId:      "stream-1",
				InternalName:  "internal-1",
				TenantId:      "tenant-1",
				BillingModel:  "postpaid",
				ProcessesJson: gatewayTemplate,
				Allowances:    tc.allowances,
			})
			cached, ok := p.streamCache.Peek("process:internal-1")
			if !ok {
				t.Fatal("managed stream process config was not cached")
			}
			processes, _ := cached.(string)
			if !mist.HasLivepeerProcesses(processes) {
				t.Fatalf("Livepeer transcoding was removed from the process config: %s", processes)
			}
		})
	}
}
