package control

import (
	"fmt"
	"testing"
	"time"
)

func BenchmarkNodeSuspended(b *testing.B) {
	for i := range 1000 {
		suspendedNodes.Store(fmt.Sprintf("edge-%d", i), suspendedNode{tenantID: "bench", seenAt: time.Now()})
	}
	b.Cleanup(func() { forgetSuspendedTenant("bench") })
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			NodeSuspended("edge-none")
		}
	})
}
