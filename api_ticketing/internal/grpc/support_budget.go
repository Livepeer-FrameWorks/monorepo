package grpc

import (
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
)

const (
	// conversationsPerWindow and messagesPerWindow are how many support
	// conversations one tenant may open, and how many messages it may add to
	// open ones, per supportWindow.
	conversationsPerWindow = 5
	messagesPerWindow      = 60
	supportWindow          = time.Hour

	maxSubjectRunes   = 500
	maxMessageRunes   = 10000
	maxAttributeRunes = 2000
)

// supportBudget counts what each tenant sent in its current window. Every
// account may ask for support, so nothing else bounds what one account can put
// in the support inbox.
type supportBudget struct {
	limit   int
	mu      sync.Mutex
	windows map[string]supportCount
	pruned  time.Time
}

type supportCount struct {
	started time.Time
	count   int
}

func newSupportBudget(limit int) *supportBudget {
	return &supportBudget{limit: limit, windows: make(map[string]supportCount)}
}

func (b *supportBudget) take(tenantID string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if now.Sub(b.pruned) >= supportWindow {
		b.pruned = now
		for id, window := range b.windows {
			if now.Sub(window.started) >= supportWindow {
				delete(b.windows, id)
			}
		}
	}
	window, open := b.windows[tenantID]
	if !open || now.Sub(window.started) >= supportWindow {
		window = supportCount{started: now}
	}
	if window.count >= b.limit {
		return false
	}
	window.count++
	b.windows[tenantID] = window
	return true
}

// checkLengths refuses a subject or message over its limit.
func checkLengths(subject, message string) error {
	if utf8.RuneCountInString(subject) > maxSubjectRunes || utf8.RuneCountInString(message) > maxMessageRunes {
		return grpcutil.UsageRefusalError(grpcutil.MessageTooLong, 0)
	}
	return nil
}

// boundedAttributes copies attributes with each value cut to maxAttributeRunes.
func boundedAttributes(attributes map[string]string) map[string]string {
	bounded := make(map[string]string, len(attributes)+1)
	for key, value := range attributes {
		if runes := []rune(value); len(runes) > maxAttributeRunes {
			value = string(runes[:maxAttributeRunes])
		}
		bounded[key] = value
	}
	return bounded
}
