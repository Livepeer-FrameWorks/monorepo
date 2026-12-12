package control

import (
	"errors"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// LiveSourceOfflineRetryAfter is the delay advised to a viewer of an offline
// stream, and the time a cache may serve that answer. Players and CDNs that
// poll an offline stream then ask about once per interval instead of on
// every segment request.
const LiveSourceOfflineRetryAfter = 2 * time.Second

// refusalLogLimiter admits one log line per key per interval.
type refusalLogLimiter struct {
	mu       sync.Mutex
	interval time.Duration
	now      func() time.Time
	last     map[string]time.Time
}

func newRefusalLogLimiter(interval time.Duration, now func() time.Time) *refusalLogLimiter {
	return &refusalLogLimiter{interval: interval, now: now, last: make(map[string]time.Time)}
}

// refusalLogLimiterPruneAt is the key count at which expired keys are dropped,
// so a scan over many distinct offline streams cannot grow the map unbounded.
const refusalLogLimiterPruneAt = 4096

func (l *refusalLogLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if last, seen := l.last[key]; seen && now.Sub(last) < l.interval {
		return false
	}
	if len(l.last) >= refusalLogLimiterPruneAt {
		for other, last := range l.last {
			if now.Sub(last) >= l.interval {
				delete(l.last, other)
			}
		}
	}
	l.last[key] = now
	return true
}

var noPublisherRefusals = newRefusalLogLimiter(time.Minute, time.Now)

// LogLiveViewerNoPublisher records a live viewer resolve refused because the
// stream has no present publisher. Each refusal is counted; one line per
// stream per minute is logged, since a player polling an offline stream asks
// many times a second and each line would say the same thing.
func LogLiveViewerNoPublisher(logger logging.Logger, path, tenantID, internalName string, fields logging.Fields, err error) {
	state := "offline"
	if errors.Is(err, ErrLiveSourceStarting) {
		state = "starting"
	}
	logged := logger != nil && noPublisherRefusals.allow(tenantID+"/"+internalName)
	if controlMetrics != nil && controlMetrics.LiveViewerNoPublisher != nil {
		loggedLabel := "false"
		if logged {
			loggedLabel = "true"
		}
		controlMetrics.LiveViewerNoPublisher.WithLabelValues(path, state, loggedLabel).Inc()
	}
	if logged {
		logger.WithError(err).WithFields(fields).Info("Live viewer resolve refused: no present publisher (repeats for this stream within a minute are counted in foghorn_live_viewer_no_publisher_total, not logged)")
	}
}
