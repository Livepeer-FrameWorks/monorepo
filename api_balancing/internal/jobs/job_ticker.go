package jobs

import (
	"hash/fnv"
	"sync"
	"time"
)

// JobTicker ticks every interval like a time.Ticker, at a phase of its own.
// Foghorn starts all its jobs within one second; on plain tickers every job of
// one interval would tick at the same instant for the life of the process and
// queue for the background pool's connections together.
type JobTicker struct {
	C    <-chan time.Time
	stop chan struct{}
	once sync.Once
}

// NewJobTicker returns a ticker for the job loop named job. Its first tick
// comes at a point within the first interval that job's name fixes, so it is
// never later than a plain ticker's first tick, and not before notBefore,
// which a job that runs its own first pass after a startup delay passes so the
// ticker does not run ahead of that pass. Like a time.Ticker it drops ticks
// the loop is too busy to receive.
func NewJobTicker(job string, interval, notBefore time.Duration) *JobTicker {
	ticks := make(chan time.Time, 1)
	t := &JobTicker{C: ticks, stop: make(chan struct{})}
	first := interval - tickPhase(job, interval)
	for first < notBefore {
		first += interval
	}
	go t.run(ticks, first, interval)
	return t
}

// tickPhase is the job's fixed offset in [0, interval).
func tickPhase(job string, interval time.Duration) time.Duration {
	if interval <= 0 {
		return 0
	}
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(job))
	return time.Duration(hash.Sum64() % uint64(interval))
}

func (t *JobTicker) run(ticks chan<- time.Time, first, interval time.Duration) {
	timer := time.NewTimer(first)
	defer timer.Stop()
	select {
	case <-t.stop:
		return
	case now := <-timer.C:
		deliverTick(ticks, now)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-t.stop:
			return
		case now := <-ticker.C:
			deliverTick(ticks, now)
		}
	}
}

func deliverTick(ticks chan<- time.Time, now time.Time) {
	select {
	case ticks <- now:
	default:
	}
}

// Stop ends the ticks. It does not close C.
func (t *JobTicker) Stop() {
	t.once.Do(func() { close(t.stop) })
}
