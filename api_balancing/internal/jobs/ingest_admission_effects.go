package jobs

import (
	"context"
	"sync"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

const (
	// admissionEffectWorkers is how many streams' effects one replica applies at once. Each effect holds
	// at most one foreground connection at a time, so publishers keep connections of that pool while the
	// restreams of a returning edge start.
	admissionEffectWorkers = 8
	// admissionEffectLease is how long a claimed effect stays this replica's. An effect starts only with
	// admissionEffectLeaseMargin left, more than admissionEffectBudget, so a sibling cannot claim a row
	// this replica is still dispatching.
	admissionEffectLease       = 30 * time.Second
	admissionEffectLeaseMargin = 15 * time.Second
	// admissionEffectBudget bounds one effect's database, Redis, Decklog and relay operations. A blocked
	// bidi stream.Send can outlive it because gRPC exposes no per-Send cancellation; receiver-side age
	// and exact ingest-generation fences make that late delivery non-destructive.
	admissionEffectBudget = 12 * time.Second
	// admissionEffectReleaseTimeout bounds handing a lease back, which also runs while the job stops.
	admissionEffectReleaseTimeout = 5 * time.Second

	admissionEffectPurgeInterval = 5 * time.Minute
	admissionEffectPurgeTimeout  = 30 * time.Second
	admissionEffectRetention     = 24 * time.Hour
)

// IngestAdmissionEffectsJob drives the durable admission-effects ledger (the mirror of the offline
// teardown job). Each obligation's legs settle by their own rules: local legs (federation live
// broadcast, Decklog delivery) complete in the Apply callback; remote legs (prior-owner drain,
// push-target activation) are dispatched here but completed only by Helmsman's generation-correlated
// acknowledgements; drain/activation/broadcast are mooted for a generation that has already ended
// while the Decklog leg remains owed. The control layer runs LOCKED phases only around durable state
// (never across the callback's dispatches — acknowledgements land on the unlocked row mid-flight),
// and a crashed replica's obligations are picked up by any sibling.
//
// Up to admissionEffectWorkers streams are served at once. The job claims only as many effects as it
// has free workers and none of a stream it is already serving, so the effects of one stream run one
// after another in admission order and a slow one delays no other stream.
type IngestAdmissionEffectsJob struct {
	logger   logging.Logger
	apply    func(context.Context, control.AdmissionEffect) (control.AdmissionEffectLegResults, error)
	interval time.Duration
	stopCh   chan struct{}
	wg       sync.WaitGroup

	// finished receives the stream key of each worker that ended and whether its stream may be claimed
	// again before the next tick.
	finished chan admissionStreamResult
}

type admissionStreamResult struct {
	stream string
	// rest keeps the stream unclaimed until the next tick: its effect went back to the ledger, claimable
	// at once by a replica with the authority it needs.
	rest bool
}

type IngestAdmissionEffectsConfig struct {
	Logger   logging.Logger
	Apply    func(context.Context, control.AdmissionEffect) (control.AdmissionEffectLegResults, error)
	Interval time.Duration
}

func NewIngestAdmissionEffectsJob(cfg IngestAdmissionEffectsConfig) *IngestAdmissionEffectsJob {
	interval := cfg.Interval
	if interval <= 0 {
		interval = time.Second
	}
	return &IngestAdmissionEffectsJob{
		logger: cfg.Logger, apply: cfg.Apply, interval: interval, stopCh: make(chan struct{}),
		finished: make(chan admissionStreamResult, admissionEffectWorkers),
	}
}

func (j *IngestAdmissionEffectsJob) Start() {
	if j.apply == nil {
		j.logger.Warn("Ingest admission-effects job not started: apply callback missing")
		return
	}
	j.wg.Add(2)
	go j.run()
	go j.purge()
}

func (j *IngestAdmissionEffectsJob) Stop() {
	if j.apply == nil {
		return
	}
	close(j.stopCh)
	j.wg.Wait()
}

func (j *IngestAdmissionEffectsJob) run() {
	defer j.wg.Done()
	ticker := NewJobTicker("ingest-admission-effects", j.interval, 0)
	defer ticker.Stop()
	ctx, cancel := untilStopped(j.stopCh)
	defer cancel()

	serving := make(map[string]struct{}, admissionEffectWorkers)
	resting := make(map[string]struct{})
	finish := func(result admissionStreamResult) {
		delete(serving, result.stream)
		if result.rest {
			resting[result.stream] = struct{}{}
		}
	}
	// backlog means the last claim filled every free worker, so more effects are probably due and a
	// worker that ends is refilled at once instead of at the next tick.
	backlog := j.fill(ctx, serving, resting)
	for {
		select {
		case <-ticker.C:
			clear(resting)
		case result := <-j.finished:
			finish(result)
			for collecting := true; collecting; {
				select {
				case result := <-j.finished:
					finish(result)
				default:
					collecting = false
				}
			}
			if !backlog {
				continue
			}
		case <-j.stopCh:
			return
		}
		if len(serving) < admissionEffectWorkers {
			backlog = j.fill(ctx, serving, resting)
		}
	}
}

// fill claims effects for the free workers and starts one worker per claimed stream. Claims are
// instance-addressed: rows durably deferred by THIS instance (an owed leg needs an authority it
// lacks) are excluded at the claim, so the authoritative replica is never starved of the SKIP LOCKED
// race. It reports whether the claim filled every free worker.
func (j *IngestAdmissionEffectsJob) fill(ctx context.Context, serving, resting map[string]struct{}) bool {
	free := admissionEffectWorkers - len(serving)
	busy := make([]string, 0, len(serving)+len(resting))
	for stream := range serving {
		busy = append(busy, stream)
	}
	for stream := range resting {
		busy = append(busy, stream)
	}
	claimCtx, cancel := context.WithTimeout(ctx, admissionEffectLeaseMargin)
	defer cancel()
	claimedAt := time.Now()
	effects, err := control.ClaimAdmissionEffects(claimCtx, free, admissionEffectLease, control.GetInstanceID(), busy...)
	if err != nil {
		if ctx.Err() == nil {
			j.logger.WithError(err).Warn("Ingest admission-effects claim failed")
		}
		return false
	}
	// The claim returns effects in admission order, which each stream's list keeps.
	byStream := make(map[string][]control.AdmissionEffect, len(effects))
	for _, effect := range effects {
		byStream[effect.StreamKey()] = append(byStream[effect.StreamKey()], effect)
	}
	for stream, owed := range byStream {
		serving[stream] = struct{}{}
		j.wg.Add(1)
		go func() {
			defer j.wg.Done()
			// The channel holds one result per worker, so this send never waits.
			j.finished <- admissionStreamResult{stream: stream, rest: j.applyStream(ctx, owed, claimedAt)}
		}()
	}
	return len(effects) >= free
}

// applyStream applies one stream's claimed effects in order and reports whether any went back to the
// ledger unapplied. Effects that would start too close to the end of their lease, or after the job
// was stopped, are handed back in one statement.
func (j *IngestAdmissionEffectsJob) applyStream(ctx context.Context, effects []control.AdmissionEffect, claimedAt time.Time) (rest bool) {
	for i, effect := range effects {
		if ctx.Err() != nil || time.Since(claimedAt) > admissionEffectLease-admissionEffectLeaseMargin {
			j.handBack(ctx, effects[i:])
			return true
		}
		deferred := false
		authority := ""
		effectCtx, cancelEffect := context.WithTimeout(ctx, admissionEffectBudget)
		_, applyErr := control.ApplyClaimedAdmissionEffect(effectCtx, effect, func(cbCtx context.Context, e control.AdmissionEffect) (control.AdmissionEffectLegResults, error) {
			legs, err := j.apply(cbCtx, e)
			if legs.Deferred && err == nil {
				deferred = true
				authority = legs.AuthorityInstance
			}
			return legs, err
		})
		cancelEffect()
		if ctx.Err() != nil && applyErr != nil {
			j.handBack(ctx, effects[i:])
			return true
		}
		releaseCtx, cancelRelease := context.WithTimeout(context.WithoutCancel(ctx), admissionEffectReleaseTimeout)
		if deferred {
			// An owed leg needs an authority this replica lacks — record that authority's instance
			// as the row's durable claim affinity so IT wins the next claim (with a staleness
			// escape if it died or the authority moved).
			rest = true
			if relErr := control.ReleaseAdmissionEffectNotOwner(releaseCtx, effect, authority); relErr != nil {
				j.logger.WithError(relErr).Warn("Failed to defer admission effect to its authoritative replica")
			}
		} else if applyErr != nil {
			j.logger.WithError(applyErr).WithFields(logging.Fields{
				"stream":     effect.InternalName,
				"generation": effect.SourceGeneration,
			}).Warn("Ingest admission effect failed; retaining for retry")
			if failErr := control.FailAdmissionEffect(releaseCtx, effect, applyErr); failErr != nil {
				j.logger.WithError(failErr).Warn("Failed to release ingest admission-effect lease")
			}
		}
		cancelRelease()
	}
	return rest
}

func (j *IngestAdmissionEffectsJob) handBack(ctx context.Context, effects []control.AdmissionEffect) {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), admissionEffectReleaseTimeout)
	defer cancel()
	if err := control.ReleaseAdmissionEffects(releaseCtx, effects); err != nil {
		j.logger.WithError(err).Warn("Failed to hand back admission effects")
	}
}

// purge deletes terminal rows past their retention: they are diagnostics, and the table gains one row
// per ingest generation. It runs beside the claims, on the background pool, so no effect waits for it.
func (j *IngestAdmissionEffectsJob) purge() {
	defer j.wg.Done()
	ticker := NewJobTicker("ingest-admission-effects-purge", admissionEffectPurgeInterval, 0)
	defer ticker.Stop()
	for {
		ctx, cancel := stoppable(j.stopCh, admissionEffectPurgeTimeout)
		if _, err := control.PurgeTerminalAdmissionEffects(ctx, admissionEffectRetention); err != nil && ctx.Err() == nil {
			j.logger.WithError(err).Warn("Failed to purge terminal effect rows")
		}
		cancel()
		select {
		case <-ticker.C:
		case <-j.stopCh:
			return
		}
	}
}
