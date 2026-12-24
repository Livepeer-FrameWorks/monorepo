package storage

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// pacedChunk is the most one read sends at once, so a lower rate takes effect within a few chunks.
	pacedChunk = 32 << 10
	// pacerCatchUp is how much time a late wake-up may make up for. It bounds the burst after an idle period.
	pacerCatchUp = 20 * time.Millisecond
	// initialPacedRate applies until the first bandwidth measurement.
	initialPacedRate = 12_500_000
)

// RecordingUploads paces every upload of a finished recording on this node. Live segments, thumbnails and
// indexes are small and have deadlines, so they do not pass through it.
var RecordingUploads = NewUploadPacer(initialPacedRate)

// UploadPacer shares one byte rate between concurrent uploads.
type UploadPacer struct {
	mu    sync.Mutex
	rate  float64
	next  time.Time
	sent  atomic.Uint64
	slots chan struct{}
}

func NewUploadPacer(bytesPerSec uint64) *UploadPacer {
	p := &UploadPacer{slots: make(chan struct{}, partUploadConcurrency)}
	p.SetRate(bytesPerSec)
	return p
}

// SetRate changes the shared rate. Zero is raised to one byte per second: an upload is slowed, never stopped.
func (p *UploadPacer) SetRate(bytesPerSec uint64) {
	p.mu.Lock()
	p.rate = float64(max(bytesPerSec, 1))
	p.mu.Unlock()
}

// Sent returns the bytes released to the network since the process started.
func (p *UploadPacer) Sent() uint64 { return p.sent.Load() }

func (p *UploadPacer) wait(ctx context.Context, n int) error {
	p.mu.Lock()
	now := time.Now()
	if earliest := now.Add(-pacerCatchUp); p.next.Before(earliest) {
		p.next = earliest
	}
	delay := p.next.Sub(now)
	p.next = p.next.Add(time.Duration(float64(n) / p.rate * float64(time.Second)))
	p.mu.Unlock()
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	p.sent.Add(uint64(n))
	return nil
}

func (p *UploadPacer) reader(ctx context.Context, r io.Reader) io.Reader {
	return &pacedReader{ctx: ctx, pacer: p, reader: r}
}

type pacedReader struct {
	ctx    context.Context
	pacer  *UploadPacer
	reader io.Reader
}

func (r *pacedReader) Read(b []byte) (int, error) {
	n, err := r.reader.Read(b[:min(len(b), pacedChunk)])
	if n > 0 {
		if waitErr := r.pacer.wait(r.ctx, n); waitErr != nil {
			return 0, waitErr
		}
	}
	return n, err
}
