package blocklist

import (
	"fmt"
	"testing"
)

func BenchmarkSnapshot20000(b *testing.B) {
	var entries []Entry
	for i := range 20000 {
		entries = append(entries,
			Entry{ID: fmt.Sprint(i), Type: PublisherCIDR, Value: fmt.Sprintf("10.%d.%d.0/24", i/256, i%256)},
			Entry{ID: fmt.Sprint(i), Type: ReferrerHost, Value: fmt.Sprintf("host-%d.example.com", i)})
	}
	snapshot := NewSnapshot(entries)
	for _, address := range []string{"203.0.113.7", "2001:db8::7"} {
		b.Run("MatchAddress/miss/"+address, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				snapshot.MatchAddress(PublisherCIDR, address)
			}
		})
	}
	b.Run("MatchHost/miss", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			snapshot.MatchHost(ReferrerHost, "www.player.customer.net")
		}
	})
	b.Run("NewSnapshot", func(b *testing.B) {
		for b.Loop() {
			NewSnapshot(entries)
		}
	})
}
