package triggers

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"
)

// The list Foghorn enforces refuses every spelling of a blocked host as a push
// target, a pull source and a referrer.
func TestBlocklistRefusesEverySpellingOfAHost(t *testing.T) {
	cache := blocklistWith(t,
		blocklist.Entry{ID: "target", Type: blocklist.TargetHost, Value: "blocked.example"},
		blocklist.Entry{ID: "referrer", Type: blocklist.ReferrerHost, Value: "blocked\u3002example"},
	)
	for _, host := range []string{"blocked\u3002example", "blocked%E3%80%82example", "cdn.blocked\uff0eexample", "\uff42locked.example", "blo\u00adcked.example", "blocked.example."} {
		for _, uri := range []string{"rtmp://" + host + "/live/key", "https://" + host + "/live/index.m3u8"} {
			if id, blocked := cache.BlockedTarget(uri); !blocked || id != "target" {
				t.Errorf("BlockedTarget(%+q) = %q, %v; want blocked", uri, id, blocked)
			}
		}
		if id, blocked := cache.BlockedReferrer("", "https://"+host+"/watch"); !blocked || id != "referrer" {
			t.Errorf("BlockedReferrer on %+q = %q, %v; want blocked", host, id, blocked)
		}
	}
	if _, blocked := cache.BlockedTarget("rtmp://blo\u200dcked.example/live/key"); !blocked {
		t.Error("a target host without a canonical form passed as not blocked")
	}
	if _, blocked := cache.BlockedTarget("rtmp://m\u00fcnchen.example/live/key"); blocked {
		t.Error("an unlisted internationalized host is refused")
	}
}
