package cmd

import (
	"context"
	"sync"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
)

// Reading one required data migration's state takes several SSH calls: the
// adoption marker, the service's install, and the service binary's own status
// command. A release reads the same states in its preflight and again in the
// pre-deploy gate of every service it upgrades.

// dataMigrationReadConcurrency bounds the data-migration states read at once.
// The reads can all land on one host, each on connections of its own, and
// sshd starts dropping new connections past ten unauthenticated at a time.
const dataMigrationReadConcurrency = 4

// readAheadDataMigrations reads the states of reqs through src at once and
// returns a source that answers those from what it read, and any other
// through src. The gates read states one requirement at a time; reading
// ahead lets them walk their requirements in order without waiting on each.
func readAheadDataMigrations(ctx context.Context, src datamigrate.StateSource, reqs []datamigrate.Requirement) datamigrate.StateSource {
	type key struct{ service, id string }
	read := make(map[key]datamigrate.LiveStatus, len(reqs))
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		slots = make(chan struct{}, dataMigrationReadConcurrency)
	)
	for _, r := range reqs {
		k := key{r.Service, r.ID}
		mu.Lock()
		_, queued := read[k]
		if !queued {
			read[k] = datamigrate.LiveStatus{}
		}
		mu.Unlock()
		if queued {
			continue
		}
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			live := src(ctx, k.service, k.id)
			mu.Lock()
			read[k] = live
			mu.Unlock()
		})
	}
	wg.Wait()
	// A read cut short by cancellation is no state; the gate reports ctx's error itself.
	if ctx.Err() != nil {
		return src
	}
	return func(ctx context.Context, service, id string) datamigrate.LiveStatus {
		if live, ok := read[key{service, id}]; ok {
			return live
		}
		return src(ctx, service, id)
	}
}

// rememberCompletedDataMigrations returns src behind the completed states the
// cluster survey in ctx holds. A required data migration that completed stays
// completed for the rest of the command, so every later gate reads it from
// the survey; any other state is read again each time.
func rememberCompletedDataMigrations(ctx context.Context, src datamigrate.StateSource) datamigrate.StateSource {
	survey := convergeSurveyFrom(ctx)
	if survey == nil {
		return src
	}
	return func(ctx context.Context, service, id string) datamigrate.LiveStatus {
		if live, ok := survey.completedDataMigration(service, id); ok {
			return live
		}
		live := src(ctx, service, id)
		if live.Reportable() && live.Status == datamigrate.StatusCompleted {
			survey.keepCompletedDataMigration(service, id, live)
		}
		return live
	}
}

func (s *convergeSurvey) completedDataMigration(service, id string) (datamigrate.LiveStatus, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	live, ok := s.completedMigrations[service+"\x00"+id]
	return live, ok
}

func (s *convergeSurvey) keepCompletedDataMigration(service, id string, live datamigrate.LiveStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.completedMigrations == nil {
		s.completedMigrations = map[string]datamigrate.LiveStatus{}
	}
	s.completedMigrations[service+"\x00"+id] = live
}
