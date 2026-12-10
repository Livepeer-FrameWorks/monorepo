package triggers

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	meteringpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/metering_contract"
)

// Livepeer transcoding is paid from the platform's TicketBroker deposit at any
// cluster load, so a Free tenant past its allowance must not keep it, while a
// Free tenant within allowance and a paying tenant keep Livepeer.
func TestFreeTierPastAllowanceTranscodesLocallyInsteadOfOnLivepeer(t *testing.T) {
	for _, tc := range []struct {
		name         string
		allowances   []*meteringpb.MeterAllowance
		wantLivepeer bool
	}{
		{"free within allowance", []*meteringpb.MeterAllowance{{Meter: "delivered_minutes", IsFreeTier: true}}, true},
		{"free past allowance", []*meteringpb.MeterAllowance{{Meter: "delivered_minutes", IsFreeTier: true, Exhausted: true}}, false},
		{"paid past included quantity", []*meteringpb.MeterAllowance{{Meter: "delivered_minutes", Exhausted: true}}, true},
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
			if got := mist.HasLivepeerProcesses(processes); got != tc.wantLivepeer {
				t.Fatalf("Livepeer in process config = %v, want %v: %s", got, tc.wantLivepeer, processes)
			}
			if !tc.wantLivepeer && processes == "[]" {
				t.Fatalf("transcoding was dropped instead of moved to local AV: %s", processes)
			}
		})
	}
}
