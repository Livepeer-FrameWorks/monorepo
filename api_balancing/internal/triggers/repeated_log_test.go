package triggers

import (
	"fmt"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/blocklist"

	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
)

func warnings(hook *logrustest.Hook) []*logrus.Entry {
	var out []*logrus.Entry
	for _, entry := range hook.AllEntries() {
		if entry.Level == logrus.WarnLevel {
			out = append(out, entry)
		}
	}
	return out
}

// An encoder that keeps reconnecting from a blocked network logs its first
// refusal at once and then one line per interval with the number refused.
func TestRepeatedBlockedPublishesLogOnceThenACount(t *testing.T) {
	p := newTestProcessor(t)
	logger, hook := logrustest.NewNullLogger()
	p.logger = logger
	at := time.Unix(1_700_000_000, 0)
	p.blockedPublishLog.now = func() time.Time { return at }
	p.SetBlocklist(blocklistWith(t, blocklist.Entry{ID: "entry-1", Type: blocklist.PublisherCIDR, Value: "203.0.113.0/24"}))

	publish := func(n int) {
		for i := range n {
			if _, _, err := p.handlePushRewrite(pushRewriteFrom(fmt.Sprintf("attempt-%d-%d", at.Unix(), i), "sk-blocked", "203.0.113.50", "RTMP")); err == nil {
				t.Fatal("blocked network was admitted")
			}
		}
	}
	publish(50)
	got := warnings(hook)
	if len(got) != 1 || got[0].Data["blocklist_entry_id"] != "entry-1" || got[0].Data["publisher_address"] != "203.0.113.50" {
		t.Fatalf("50 refusals logged %d warnings, want the first one: %v", len(got), got)
	}

	at = at.Add(repeatedLogInterval)
	p.blockedPublishLog.sweep()
	got = warnings(hook)
	if len(got) != 2 || got[1].Data["repeated"] != 49 || got[1].Data["blocklist_entry_id"] != "entry-1" {
		t.Fatalf("after the interval: %v, want one line counting 49", got)
	}

	at = at.Add(repeatedLogInterval)
	p.blockedPublishLog.sweep()
	if got := warnings(hook); len(got) != 2 {
		t.Fatalf("a quiet interval logged: %v", got[2:])
	}
	publish(1)
	if got := warnings(hook); len(got) != 3 {
		t.Fatalf("a refusal after a quiet interval logged %d lines, want 3", len(got))
	}
}

func TestRepeatedLogBoundsItsKeysAndCountsWithoutASweep(t *testing.T) {
	logger, hook := logrustest.NewNullLogger()
	at := time.Unix(1_700_000_000, 0)
	l := repeatedLog{now: func() time.Time { return at }}
	for i := range maxRepeatedLogKeys + 500 {
		l.warn(fmt.Sprint(i), logger.WithField("n", i), "refused")
	}
	if len(l.windows) > maxRepeatedLogKeys+1 {
		t.Fatalf("held %d keys, want at most %d", len(l.windows), maxRepeatedLogKeys+1)
	}
	if got := len(hook.AllEntries()); got != maxRepeatedLogKeys+1 {
		t.Fatalf("logged %d lines, want %d", got, maxRepeatedLogKeys+1)
	}
	hook.Reset()
	l.warn("0", logger.WithField("n", 0), "refused")
	at = at.Add(repeatedLogInterval)
	l.warn("0", logger.WithField("n", 0), "refused")
	if got := hook.AllEntries(); len(got) != 1 || got[0].Data["repeated"] != 2 {
		t.Fatalf("elapsed interval logged %v, want one line counting 2", got)
	}
}
