package database

import (
	"context"
	"database/sql"
)

type backgroundPoolKey struct{}

// WithBackgroundPool marks ctx as belonging to background work, whose queries
// go to the background pool of a service that has one (PoolFor). A service
// marks the context of each worker it starts, so code that requests and workers
// share takes its connections from the pool of whoever runs it.
func WithBackgroundPool(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundPoolKey{}, struct{}{})
}

// PoolFor returns background for a context marked by WithBackgroundPool and
// foreground for every other. A nil background means the service has one pool.
func PoolFor(ctx context.Context, foreground, background *sql.DB) *sql.DB {
	if ctx.Value(backgroundPoolKey{}) != nil && background != nil {
		return background
	}
	return foreground
}
