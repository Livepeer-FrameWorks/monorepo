package handlers

import (
	"slices"
	"time"

	sidecarcfg "frameworks/api_sidecar/internal/config"
	"frameworks/api_sidecar/internal/netstat"
	"frameworks/api_sidecar/internal/storage"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/capacity"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const (
	// uploadBudgetInterval stays above the sampler's one-second minimum window.
	uploadBudgetInterval = 1250 * time.Millisecond
	// otherTrafficHold is how many samples a traffic peak keeps uploads low. Viewers fetch segments in bursts,
	// and the gap between two bursts is not free bandwidth.
	otherTrafficHold = 5

	// Shares of the node's outgoing budget, in percent. Both minimums fit in the headroom that viewer
	// admission leaves above capacity.MaxUtilization.
	uploadMinimumPercent      = 2  // keeps recordings draining on a node full of viewers
	uploadDiskPressurePercent = 10 // a full disk stops new recordings
	uploadUnmeasuredPercent   = 10
	uploadRampPercent         = 10 // most the rate may grow per sample

	// uploadMinimumRate moves four 64 MiB parts at once within 15 minutes: a PUT is cut off after 30. On a
	// line too small for it, the minimum is the whole headroom instead.
	uploadMinimumRate = 300_000
)

var recordingUploadLimit = promauto.NewGauge(prometheus.GaugeOpts{
	Namespace: "helmsman",
	Name:      "recording_upload_limit_bytes_per_second",
	Help:      "Rate shared by uploads of finished recordings to object storage",
})

// uploadBudget gives finished-recording uploads the outgoing bandwidth nothing else uses.
type uploadBudget struct {
	pacer        *storage.UploadPacer
	reader       netstat.Reader
	budget       func() uint64
	diskPressure func() bool

	sampler  *netstat.Sampler
	lastSent uint64
	others   []uint64
	rate     uint64
}

func newUploadBudget(pacer *storage.UploadPacer, reader netstat.Reader, diskPressure func() bool) *uploadBudget {
	return &uploadBudget{
		pacer: pacer, reader: reader, budget: sidecarcfg.ConfiguredBandwidthLimitBytesPerSec, diskPressure: diskPressure,
		sampler: netstat.NewSampler(uploadBudgetInterval),
	}
}

func (b *uploadBudget) run(stop <-chan struct{}) {
	ticker := time.NewTicker(uploadBudgetInterval)
	defer ticker.Stop()
	for {
		b.step()
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
	}
}

func (b *uploadBudget) step() {
	budget := b.budget()
	if budget == 0 {
		budget = capacity.DefaultBudget
	}
	target := max(b.target(budget), b.minimum(budget))
	// Give bandwidth back at once; take it gradually.
	b.rate = min(target, b.rate+budget/100*uploadRampPercent)
	b.pacer.SetRate(b.rate)
	recordingUploadLimit.Set(float64(b.rate))
}

func (b *uploadBudget) minimum(budget uint64) uint64 {
	percent := uint64(uploadMinimumPercent)
	if b.diskPressure() {
		percent = uploadDiskPressurePercent
	}
	headroom := budget - uint64(float64(budget)*capacity.MaxUtilization)
	return max(budget/100*percent, min(uploadMinimumRate, headroom))
}

func (b *uploadBudget) target(budget uint64) uint64 {
	snapshot, err := b.reader.Read()
	if err != nil {
		b.sampler.Invalidate()
		b.others = nil
		return budget / 100 * uploadUnmeasuredPercent
	}
	sent := b.pacer.Sent()
	sample := b.sampler.Sample(snapshot)
	uploaded := bytesPerSecond(sent-b.lastSent, sample.WindowEnd.Sub(sample.WindowStart))
	b.lastSent = sent
	if !sample.Valid {
		return budget / 100 * uploadUnmeasuredPercent
	}
	b.others = append(b.others, sample.Up-min(uploaded, sample.Up))
	if len(b.others) > otherTrafficHold {
		b.others = b.others[1:]
	}
	ceiling := uint64(float64(budget) * capacity.TargetUtilization)
	return ceiling - min(slices.Max(b.others), ceiling)
}

func bytesPerSecond(n uint64, elapsed time.Duration) uint64 {
	if elapsed <= 0 {
		return 0
	}
	return uint64(float64(n) / elapsed.Seconds())
}
