package handlers

import (
	"context"
	"sync"
	"time"

	"frameworks/api_sidecar/internal/appconfig"
	"frameworks/api_sidecar/internal/updater"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

// The local MistProcAV's dialect is read from the controller while a blocking
// trigger waits for Helmsman's answer. Mist gives a trigger handler 5 seconds to
// answer one attempt (HTTP::Downloader dataTimeout 5, used by
// Triggers::handleTrigger, on both Mist lines), so the read is bounded well
// inside that:
//   - one capability read is given localMistAVDialectProbeTimeout;
//   - a trigger starts that read when it arrives (prefetchLocalMistAVDialect),
//     so it runs alongside the trigger's other work, and waits for it until
//     localMistAVDialectTriggerBudget after its arrival at the latest.
//
// The capability read is served by MistController from the capabilities it
// read at start, while STREAM_PROCESS is fired by the stream's MistInBuffer and
// PROCESS_REPLACE by a MistUtilTrigger it starts, so a trigger waiting on
// Helmsman never holds up the controller's answer.
const (
	localMistAVDialectProbeTimeout  = 750 * time.Millisecond
	localMistAVDialectTriggerBudget = 4250 * time.Millisecond
	localMistAVDialectMinBackoff    = time.Second
	localMistAVDialectMaxBackoff    = 30 * time.Second
)

var (
	// probeLocalMistAVDialect reads the local MistProcAV's option dialect with a
	// client for cfg.
	probeLocalMistAVDialect = func(ctx context.Context, log logging.Logger, cfg mist.ClientConfig) (mist.AVOptionDialect, error) {
		return mist.NewClient(log, cfg).AVOptionDialectContext(ctx)
	}

	localMistAVDialectMu    sync.Mutex
	localMistAVDialectURL   string
	localMistAVDialectCache *mist.CapabilityCache[mist.AVOptionDialect]

	avDialectUnknownLogMu   sync.Mutex
	avDialectUnknownLogged  bool
	avDialectUnknownLogFrom *mist.CapabilityCache[mist.AVOptionDialect]
)

func init() {
	updater.OnMistChanged(InvalidateLocalMistAVCapabilities)
}

// InvalidateLocalMistAVCapabilities makes the local MistProcAV's dialect unknown
// until it is read again; call it when the Mist payload changed.
func InvalidateLocalMistAVCapabilities() {
	localMistAVDialectMu.Lock()
	cache := localMistAVDialectCache
	localMistAVDialectMu.Unlock()
	if cache != nil {
		cache.Invalidate()
	}
}

// localMistAVDialect is the cache for the Mist controller Helmsman is configured
// to drive; a changed MISTSERVER_URL names another controller and starts a new one.
func localMistAVDialect() *mist.CapabilityCache[mist.AVOptionDialect] {
	url := appconfig.MistServerURL()
	localMistAVDialectMu.Lock()
	defer localMistAVDialectMu.Unlock()
	if localMistAVDialectCache == nil || localMistAVDialectURL != url {
		localMistAVDialectURL = url
		// The probe runs on its own goroutine, so it gets the client settings and
		// logger as they are now.
		log, cfg := logger, appconfig.MistClient()
		cfg.BaseURL = url
		localMistAVDialectCache = mist.NewCapabilityCache(func(ctx context.Context) (mist.AVOptionDialect, error) {
			return probeLocalMistAVDialect(ctx, log, cfg)
		}, localMistAVDialectProbeTimeout, localMistAVDialectMinBackoff, localMistAVDialectMaxBackoff)
	}
	return localMistAVDialectCache
}

// prefetchLocalMistAVDialect starts reading the local MistProcAV's dialect when
// it is not known, so a trigger's answer rarely waits for it.
func prefetchLocalMistAVDialect() {
	localMistAVDialect().Prefetch()
}

// avOptionsForLocalMist translates the AV options of a process list for the
// local MistProcAV, waiting for its dialect at most
// localMistAVDialectProbeTimeout.
func avOptionsForLocalMist(processesJSON string) string {
	return avOptionsForLocalMistBy(processesJSON, time.Now().Add(localMistAVDialectProbeTimeout))
}

// avOptionsForTrigger translates a blocking trigger's answer, waiting for the
// dialect no later than localMistAVDialectTriggerBudget after the trigger arrived.
func avOptionsForTrigger(processesJSON string, arrived time.Time) string {
	return avOptionsForLocalMistBy(processesJSON, arrived.Add(localMistAVDialectTriggerBudget))
}

// avOptionsForLocalMistBy translates the AV options of a process list for the
// local MistProcAV (mist.AdaptAVOptions) right before the list reaches it,
// waiting for its dialect until deadline. A list with nothing to translate never
// asks the Mist. While the dialect is unknown, gopsize is left out
// (mist.StripAVGOPSize) and nothing else is added.
func avOptionsForLocalMistBy(processesJSON string, deadline time.Time) string {
	if !mist.HasAdaptableAVOptions(processesJSON) {
		return processesJSON
	}
	cache := localMistAVDialect()
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	dialect, known, err := cache.Value(ctx)
	cancel()
	if known {
		return mist.AdaptAVOptions(processesJSON, dialect)
	}
	avDialectUnknownLogMu.Lock()
	first := !avDialectUnknownLogged || avDialectUnknownLogFrom != cache
	avDialectUnknownLogged, avDialectUnknownLogFrom = true, cache
	avDialectUnknownLogMu.Unlock()
	if first && logger != nil {
		logger.WithError(err).WithFields(logging.Fields{"mist_url": appconfig.MistServerURL()}).
			Warn("Local MistProcAV's option dialect is not known; AV processes are sent without gopsize")
	}
	return mist.StripAVGOPSize(processesJSON)
}
