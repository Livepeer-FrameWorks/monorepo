package control

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
)

// inventoryCommitReplays bounds how often one inventory write is replayed after YugabyteDB refused its COMMIT.
const inventoryCommitReplays = 3

// withInventoryTx runs one node inventory write as a transaction on conn, with the shared replay of retryable errors.
// It also replays a transaction whose COMMIT YugabyteDB refused with XX000 "Commit of transaction that requires
// restart is not allowed", which the shared replay does not cover. A refused COMMIT did not commit, and every
// inventory write is guarded by the node's report watermark, so a replay either applies the write once or finds a
// newer report and rolls back. The same error from a statement in fn is returned unchanged.
func withInventoryTx(ctx context.Context, conn database.PostgresTxBeginner, fn func(*sql.Tx) error) error {
	var err error
	for replay := 0; ; replay++ {
		var bodyErr error
		err = database.WithRetryablePostgresTxBeginner(ctx, conn, nil, func(tx *sql.Tx) error {
			bodyErr = fn(tx)
			return bodyErr
		})
		if bodyErr != nil || !isRefusedRestartCommit(err) || replay == inventoryCommitReplays {
			return err
		}
		inventoryCommitReplayed(err, replay+1)
		timer := time.NewTimer(time.Duration(replay+1) * 25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
	}
}

// inventoryCommitReplayed is called before each replay of a refused COMMIT.
var inventoryCommitReplayed = func(err error, replay int) {
	controlLogger().WithError(err).WithField("replay", replay).Warn("Replaying node inventory write whose COMMIT was refused for a restart")
}

func isRefusedRestartCommit(err error) bool {
	return database.SQLState(err) == "XX000" &&
		strings.Contains(strings.ToLower(err.Error()), "commit of transaction that requires restart is not allowed")
}
