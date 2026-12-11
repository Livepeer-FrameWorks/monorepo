// Package playbackdiag counts, in memory on each Foghorn replica, the viewer
// refusals, denials, use-grant and unavailable answers this replica gave, by stream, edge,
// reason and token key ID. `frameworks cluster diagnose playback` reads them
// through Foghorn's DiagnosePlayback RPC; no metrics backend is involved.
// Counts are per minute, kept for a bounded time and a bounded number of
// series, and lost on restart.
package playbackdiag

import (
	"slices"
	"strings"
	"sync"
	"time"
)

// Outcome kinds.
const (
	// KindRefusal is a PLAY_REWRITE refusal with its reason (offline, owner
	// suspended, payment required, capacity, placement, ...).
	KindRefusal = "refusal"
	// KindDenial is a viewer the playback policy denied (token, origin or
	// webhook reasons).
	KindDenial = "denial"
	// KindUseGrant is a viewer decision Foghorn could not make and handed to
	// the edge's saved playback grant.
	KindUseGrant = "use_grant"
	// KindUnavailable is a viewer request Foghorn answered as unavailable for
	// a fault a retry can clear, with the stage that failed as its reason.
	KindUnavailable = "unavailable"
)

// Outcome is one answer to count.
type Outcome struct {
	Stream string
	Node   string
	Kind   string
	Reason string
	Kid    string
	At     time.Time
}

// Row is the count of one series since the requested time.
type Row struct {
	Stream string
	Node   string
	Kind   string
	Reason string
	Kid    string
	Count  int64
	Last   time.Time
}

type seriesKey struct {
	stream, node, kind, reason, kid string
}

type minuteCount struct {
	minute time.Time
	count  int64
}

// Options bound a Recorder.
type Options struct {
	Retention time.Duration
	MaxSeries int
	Now       func() time.Time
}

// Recorder holds the counts of one replica.
type Recorder struct {
	opts    Options
	mu      sync.Mutex
	series  map[seriesKey][]minuteCount
	last    map[seriesKey]time.Time
	dropped int64
}

// New returns an empty recorder.
func New(opts Options) *Recorder {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Recorder{opts: opts, series: map[seriesKey][]minuteCount{}, last: map[seriesKey]time.Time{}}
}

// Default is the recorder of this Foghorn process: 24 hours, 20,000 series.
var Default = New(Options{Retention: 24 * time.Hour, MaxSeries: 20000})

// Record counts one outcome. An outcome without a stream or kind is ignored.
func (r *Recorder) Record(o Outcome) {
	if r == nil || strings.TrimSpace(o.Stream) == "" || o.Kind == "" {
		return
	}
	if o.At.IsZero() {
		o.At = r.opts.Now()
	}
	key := seriesKey{stream: o.Stream, node: o.Node, kind: o.Kind, reason: o.Reason, kid: o.Kid}
	minute := o.At.UTC().Truncate(time.Minute)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked()
	counts, exists := r.series[key]
	if !exists && r.opts.MaxSeries > 0 && len(r.series) >= r.opts.MaxSeries {
		r.dropped++
		return
	}
	if n := len(counts); n > 0 && counts[n-1].minute.Equal(minute) {
		counts[n-1].count++
	} else {
		counts = append(counts, minuteCount{minute: minute, count: 1})
		slices.SortFunc(counts, func(a, b minuteCount) int { return a.minute.Compare(b.minute) })
	}
	r.series[key] = counts
	if o.At.After(r.last[key]) {
		r.last[key] = o.At
	}
}

// pruneLocked drops minutes older than the retention, and series left empty.
func (r *Recorder) pruneLocked() {
	if r.opts.Retention <= 0 {
		return
	}
	cutoff := r.opts.Now().UTC().Add(-r.opts.Retention)
	for key, counts := range r.series {
		i := 0
		for i < len(counts) && counts[i].minute.Before(cutoff.Truncate(time.Minute)) {
			i++
		}
		if i == len(counts) {
			delete(r.series, key)
			delete(r.last, key)
			continue
		}
		if i > 0 {
			r.series[key] = slices.Clone(counts[i:])
		}
	}
}

// Read returns the series counted at or after since, for the given stream
// names (any of a stream's names: internal name with or without its runtime
// prefix, or playback ID), or for every stream when names is empty.
func (r *Recorder) Read(names []string, since time.Time) []Row {
	if r == nil {
		return nil
	}
	wanted := map[string]bool{}
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			wanted[strings.ToLower(name)] = true
			wanted[strings.ToLower(baseName(name))] = true
		}
	}
	sinceMinute := since.UTC().Truncate(time.Minute)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked()
	var rows []Row
	for key, counts := range r.series {
		if len(wanted) > 0 && !wanted[strings.ToLower(key.stream)] && !wanted[strings.ToLower(baseName(key.stream))] {
			continue
		}
		var total int64
		for _, c := range counts {
			if !c.minute.Before(sinceMinute) {
				total += c.count
			}
		}
		if total == 0 {
			continue
		}
		rows = append(rows, Row{Stream: key.stream, Node: key.node, Kind: key.kind, Reason: key.reason, Kid: key.kid, Count: total, Last: r.last[key]})
	}
	slices.SortFunc(rows, func(a, b Row) int {
		return strings.Compare(a.Stream+"\x00"+a.Node+"\x00"+a.Kind+"\x00"+a.Reason+"\x00"+a.Kid, b.Stream+"\x00"+b.Node+"\x00"+b.Kind+"\x00"+b.Reason+"\x00"+b.Kid)
	})
	return rows
}

// Dropped is the number of outcomes not counted because the series limit
// was reached.
func (r *Recorder) Dropped() int64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped
}

// Retention is how far back the counts reach.
func (r *Recorder) Retention() time.Duration {
	if r == nil {
		return 0
	}
	return r.opts.Retention
}

// baseName strips a runtime prefix such as "live+".
func baseName(name string) string {
	if _, rest, ok := strings.Cut(name, "+"); ok {
		return rest
	}
	return name
}
