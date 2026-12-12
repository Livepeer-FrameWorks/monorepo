package control

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/sirupsen/logrus"
)

// Players polling an offline stream ask many times a second. One log line per
// stream per minute says what happened; the counter carries the volume.
func TestNoPublisherRefusalLogsOncePerStreamPerMinute(t *testing.T) {
	now := time.Unix(1800000000, 0)
	limiter := newRefusalLogLimiter(time.Minute, func() time.Time { return now })
	previous := noPublisherRefusals
	noPublisherRefusals = limiter
	t.Cleanup(func() { noPublisherRefusals = previous })

	var out bytes.Buffer
	logger := logrus.New()
	logger.SetOutput(&out)
	refuse := func(stream string) {
		LogLiveViewerNoPublisher(logger, "http", "tenant", stream, logging.Fields{"internal_name": stream}, ErrLiveSourceOffline)
	}
	lines := func() int { return strings.Count(out.String(), "no present publisher") }

	for range 50 {
		refuse("stream-a")
	}
	if got := lines(); got != 1 {
		t.Fatalf("50 refusals of one stream logged %d lines, want 1", got)
	}
	refuse("stream-b")
	if got := lines(); got != 2 {
		t.Fatalf("another stream's first refusal was suppressed: %d lines", got)
	}
	now = now.Add(time.Minute)
	refuse("stream-a")
	if got := lines(); got != 3 {
		t.Fatalf("a refusal a minute later was suppressed: %d lines", got)
	}
}
