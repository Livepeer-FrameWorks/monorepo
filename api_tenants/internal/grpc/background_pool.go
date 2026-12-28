package grpc

import (
	"context"
	"database/sql"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	fwserver "github.com/Livepeer-FrameWorks/monorepo/pkg/server"
)

// dbFor returns the pool that serves ctx: the background pool for a worker, the
// request pool for everything else.
func (s *QuartermasterServer) dbFor(ctx context.Context) *sql.DB {
	return database.PoolFor(ctx, s.db, s.backgroundDB)
}

// goBackground runs a worker whose queries use the background pool.
func goBackground(workers *fwserver.Workers, run func(context.Context)) {
	workers.Go(func(ctx context.Context) { run(database.WithBackgroundPool(ctx)) })
}
