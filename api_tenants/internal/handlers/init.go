package handlers

import (
	"context"
	"database/sql"

	fwdb "github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

var (
	db *sql.DB
	// backgroundDB serves the poller and the gRPC watches; nil uses db.
	backgroundDB *sql.DB
	logger       logging.Logger
)

// Init initializes the handlers with database and logger (for health poller)
func Init(database *sql.DB, log logging.Logger) {
	db = database
	logger = log
}

// SetBackgroundDB gives the poller and the gRPC watches their own pool. Set once
// at startup before StartHealthPoller.
func SetBackgroundDB(database *sql.DB) { backgroundDB = database }

// backgroundContext is the context of the poller's and the watches' queries.
func backgroundContext() context.Context {
	return fwdb.WithBackgroundPool(context.Background())
}

func dbFor(ctx context.Context) *sql.DB { return fwdb.PoolFor(ctx, db, backgroundDB) }
