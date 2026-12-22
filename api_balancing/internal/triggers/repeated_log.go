package triggers

import (
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

const (
	// repeatedLogInterval is how often a repeating refusal is logged again.
	repeatedLogInterval = 5 * time.Minute
	// maxRepeatedLogKeys bounds the refusals told apart at once. Further ones
	// share a single key.
	maxRepeatedLogKeys = 4096
)

// repeatedLog writes the first warning of a key at once and then, while it
// keeps repeating, one line per repeatedLogInterval that counts the ones not
// written. The zero value is ready to use.
type repeatedLog struct {
	now func() time.Time

	mu      sync.Mutex
	windows map[string]*repeatedLogWindow
}

type repeatedLogWindow struct {
	since   time.Time
	count   int
	last    *logrus.Entry
	message string
}

func (l *repeatedLog) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

// warn logs entry, or counts it when key was logged within the interval.
func (l *repeatedLog) warn(key string, entry *logrus.Entry, message string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	at := l.clock()
	if l.windows == nil {
		l.windows = make(map[string]*repeatedLogWindow)
	}
	window, ok := l.windows[key]
	if !ok && len(l.windows) >= maxRepeatedLogKeys {
		key = ""
		window, ok = l.windows[key]
	}
	if !ok {
		l.windows[key] = &repeatedLogWindow{since: at}
		entry.Warn(message)
		return
	}
	window.count++
	window.last, window.message = entry, message
	if at.Sub(window.since) >= repeatedLogInterval {
		window.write(at)
	}
}

// sweep writes the counts whose interval has passed and forgets the keys that
// did not repeat.
func (l *repeatedLog) sweep() {
	l.mu.Lock()
	defer l.mu.Unlock()
	at := l.clock()
	for key, window := range l.windows {
		switch {
		case at.Sub(window.since) < repeatedLogInterval:
		case window.count == 0:
			delete(l.windows, key)
		default:
			window.write(at)
		}
	}
}

func (w *repeatedLogWindow) write(at time.Time) {
	w.last.WithFields(logrus.Fields{"repeated": w.count, "repeated_since": w.since.UTC().Format(time.RFC3339)}).
		Warn(w.message + " (repeated)")
	w.since, w.count, w.last = at, 0, nil
}
