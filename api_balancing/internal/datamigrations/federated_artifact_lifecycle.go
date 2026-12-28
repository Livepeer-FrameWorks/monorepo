package datamigrations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

const (
	FederatedArtifactLifecycleID       = "foghorn_federated_artifact_lifecycle_v0_3_0"
	FederatedPointerPurgeEligibilityID = "foghorn_federated_pointer_purge_eligibility_v0_3_0"
	TerminalSyncStatusID               = "foghorn_terminal_sync_status_v0_3_13"
	ChapterRetentionID                 = "foghorn_chapter_retention_from_recording_v0_3_26"
)

var registerOnce sync.Once

func Register() {
	registerOnce.Do(func() {
		datamigrate.Register(datamigrate.Migration{
			ID: FederatedArtifactLifecycleID, Service: "foghorn", IntroducedIn: "v0.3.0",
			Description: "normalize legacy federation routing pointers into the managed artifact lifecycle",
			Run:         runFederatedArtifactLifecycle,
			Verify:      verifyFederatedArtifactLifecycle,
		})
		datamigrate.Register(datamigrate.Migration{
			ID: FederatedPointerPurgeEligibilityID, Service: "foghorn", IntroducedIn: "v0.3.0",
			Description: "preserve federated pointer age when the dedicated purge clock is introduced",
			DependsOn:   []string{FederatedArtifactLifecycleID},
			Run:         runFederatedPointerPurgeEligibility,
			Verify:      verifyFederatedPointerPurgeEligibility,
		})
		datamigrate.Register(datamigrate.Migration{
			ID: TerminalSyncStatusID, Service: "foghorn", IntroducedIn: "v0.3.13",
			Description: "settle sync_status on artifacts that reached a terminal status while a sync was in progress",
			Run:         runTerminalSyncStatus,
			Verify:      verifyTerminalSyncStatus,
		})
		datamigrate.Register(datamigrate.Migration{
			ID: ChapterRetentionID, Service: "foghorn", IntroducedIn: "v0.3.26",
			Description: "give chapters left without a retention by a stop race the retention of their recording",
			Run:         runChapterRetention,
			Verify:      verifyChapterRetention,
		})
	})
}

func runFederatedPointerPurgeEligibility(ctx context.Context, db datamigrate.DB, opts datamigrate.RunOptions) (datamigrate.Progress, error) {
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = 1000
	}
	queries, err := generatedQueries(db)
	if err != nil {
		return datamigrate.Progress{}, err
	}
	if opts.DryRun {
		pending, countErr := queries.CountFederatedPointerPurgeEligibilityBatch(ctx, int32(batchSize))
		if countErr != nil {
			return datamigrate.Progress{}, fmt.Errorf("preview federated pointer purge eligibility: %w", countErr)
		}
		return previewProgress(pending, batchSize), nil
	}
	row, err := queries.BackfillFederatedPointerPurgeEligibilityBatch(ctx, int32(batchSize))
	if err != nil {
		return datamigrate.Progress{}, fmt.Errorf("backfill federated pointer purge eligibility: %w", err)
	}
	return datamigrate.Progress{Scanned: row.ScannedCount, Changed: row.ChangedCount, Done: row.ScannedCount < int64(batchSize)}, nil
}

func verifyFederatedPointerPurgeEligibility(ctx context.Context, db datamigrate.DB) error {
	queries, err := generatedQueries(db)
	if err != nil {
		return err
	}
	remaining, err := queries.CountFederatedPointersWithUnnormalizedPurgeEligibility(ctx)
	if err != nil {
		return fmt.Errorf("verify federated pointer purge eligibility: %w", err)
	}
	if remaining != 0 {
		return fmt.Errorf("federated pointer purge eligibility has %d rows remaining", remaining)
	}
	return nil
}

func runFederatedArtifactLifecycle(ctx context.Context, db datamigrate.DB, opts datamigrate.RunOptions) (datamigrate.Progress, error) {
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = 1000
	}
	queries, err := generatedQueries(db)
	if err != nil {
		return datamigrate.Progress{}, err
	}
	if opts.DryRun {
		pending, countErr := queries.CountFederatedArtifactLifecycleBatch(ctx, int32(batchSize))
		if countErr != nil {
			return datamigrate.Progress{}, fmt.Errorf("preview federated artifact lifecycle: %w", countErr)
		}
		return previewProgress(pending, batchSize), nil
	}
	row, err := queries.BackfillFederatedArtifactLifecycleBatch(ctx, int32(batchSize))
	if err != nil {
		return datamigrate.Progress{}, fmt.Errorf("backfill federated artifact lifecycle: %w", err)
	}
	return datamigrate.Progress{Scanned: row.ScannedCount, Changed: row.ChangedCount, Done: row.ScannedCount < int64(batchSize)}, nil
}

func verifyFederatedArtifactLifecycle(ctx context.Context, db datamigrate.DB) error {
	queries, err := generatedQueries(db)
	if err != nil {
		return err
	}
	remaining, err := queries.CountLegacyFederatedArtifactPointers(ctx)
	if err != nil {
		return fmt.Errorf("verify federated artifact lifecycle: %w", err)
	}
	if remaining != 0 {
		return fmt.Errorf("federated artifact lifecycle has %d rows remaining", remaining)
	}
	return nil
}

func runTerminalSyncStatus(ctx context.Context, db datamigrate.DB, opts datamigrate.RunOptions) (datamigrate.Progress, error) {
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = 1000
	}
	queries, err := generatedQueries(db)
	if err != nil {
		return datamigrate.Progress{}, err
	}
	if opts.DryRun {
		pending, countErr := queries.CountTerminalSyncStatusBatch(ctx, int32(batchSize))
		if countErr != nil {
			return datamigrate.Progress{}, fmt.Errorf("preview terminal sync status: %w", countErr)
		}
		return previewProgress(pending, batchSize), nil
	}
	row, err := queries.BackfillTerminalSyncStatusBatch(ctx, int32(batchSize))
	if err != nil {
		return datamigrate.Progress{}, fmt.Errorf("backfill terminal sync status: %w", err)
	}
	return datamigrate.Progress{Scanned: row.ScannedCount, Changed: row.ChangedCount, Done: row.ScannedCount < int64(batchSize)}, nil
}

func verifyTerminalSyncStatus(ctx context.Context, db datamigrate.DB) error {
	queries, err := generatedQueries(db)
	if err != nil {
		return err
	}
	remaining, err := queries.CountTerminalArtifactsWithSyncInProgress(ctx)
	if err != nil {
		return fmt.Errorf("verify terminal sync status: %w", err)
	}
	if remaining != 0 {
		return fmt.Errorf("terminal sync status has %d rows remaining", remaining)
	}
	return nil
}

func runChapterRetention(ctx context.Context, db datamigrate.DB, opts datamigrate.RunOptions) (datamigrate.Progress, error) {
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = 1000
	}
	queries, err := generatedQueries(db)
	if err != nil {
		return datamigrate.Progress{}, err
	}
	if opts.DryRun {
		pending, countErr := queries.CountChapterRetentionBatch(ctx, int32(batchSize))
		if countErr != nil {
			return datamigrate.Progress{}, fmt.Errorf("preview chapter retention: %w", countErr)
		}
		return previewProgress(pending, batchSize), nil
	}
	row, err := queries.BackfillChapterRetentionBatch(ctx, int32(batchSize))
	if err != nil {
		return datamigrate.Progress{}, fmt.Errorf("backfill chapter retention: %w", err)
	}
	return datamigrate.Progress{Scanned: row.ScannedCount, Changed: row.ChangedCount, Done: row.ScannedCount < int64(batchSize)}, nil
}

func verifyChapterRetention(ctx context.Context, db datamigrate.DB) error {
	queries, err := generatedQueries(db)
	if err != nil {
		return err
	}
	remaining, err := queries.CountChaptersMissingRecordingRetention(ctx)
	if err != nil {
		return fmt.Errorf("verify chapter retention: %w", err)
	}
	if remaining != 0 {
		return fmt.Errorf("chapter retention has %d chapters remaining", remaining)
	}
	return nil
}

// previewProgress reports a dry run's next batch as would-change rows. A dry
// run receives a read-only transaction, so it counts that batch instead of
// locking and updating it; the Done rule matches the writing batch.
func previewProgress(pending int64, batchSize int) datamigrate.Progress {
	return datamigrate.Progress{Scanned: pending, Changed: pending, Done: pending < int64(batchSize)}
}

func generatedQueries(db datamigrate.DB) (*foghorndb.Queries, error) {
	queryDB, ok := db.(foghorndb.DBTX)
	if !ok {
		return nil, errors.New("foghorn data migrations require the generated Foghorn DB boundary")
	}
	return foghorndb.New(queryDB), nil
}

var runRegisteredBackground = func(ctx context.Context, db *sql.DB, batchSize int) error {
	for _, id := range []string{FederatedArtifactLifecycleID, FederatedPointerPurgeEligibilityID, TerminalSyncStatusID, ChapterRetentionID} {
		if err := datamigrate.HandleRun(ctx, func() (*sql.DB, error) { return db, nil }, io.Discard, []string{
			id, "--batch-size", strconv.Itoa(batchSize),
		}); err != nil {
			return err
		}
	}
	return nil
}

// RunBackground repairs and records the database local to this Foghorn cell.
// Each cell has its own physical database, so every service instance runs the
// registered migration against its own ledger; the shared lease makes HA
// replicas cooperative and the process context makes shutdown cancellable.
func RunBackground(ctx context.Context, db *sql.DB, logger logging.Logger) {
	Register()
	for {
		err := runRegisteredBackground(ctx, db, 1000)
		if err == nil {
			logger.Info("Foghorn data migrations complete")
			return
		}
		if ctx.Err() == nil {
			logger.WithError(err).Warn("Foghorn data migrations will retry")
		}
		delay := 5 * time.Second
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
