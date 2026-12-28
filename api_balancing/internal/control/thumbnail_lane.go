package control

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// thumbnailDatabaseLane bounds how many background-pool connections thumbnail
// mints and completions use at once in this process, so a cell far from its
// database leader keeps connections for its other background jobs. A holder
// runs only database steps in it, never object-store requests.
var thumbnailDatabaseLane = make(chan struct{}, 2)

// liveThumbnailDatabaseLane hands out the live pool's connections. Background
// jobs never use that pool, so they cannot hold up the thumbnails of a live
// stream.
var liveThumbnailDatabaseLane = make(chan struct{}, 3)

// liveThumbnailMintLaneWait is how long a live mint waits for the lane. A live
// stream asks again with its next sprite, so under overload new mints are
// dropped first and the uploads already under way can finish.
const liveThumbnailMintLaneWait = 3 * time.Second

// isLiveThumbnailKey reports whether a thumbnail key names a live stream (its
// stream_id UUID) and not an artifact (a hash without dashes).
func isLiveThumbnailKey(key string) bool {
	return len(key) == 36 && uuid.Validate(key) == nil
}

// inThumbnailLane runs database steps on the pool their kind of thumbnail
// uses, or returns the context's error when no place came free in time. Live
// steps that find the live lane full use a background place while one is free
// and the background pool has a connection to spare.
func inThumbnailLane(ctx context.Context, live bool, wait time.Duration, steps func(*sql.DB) error) error {
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	lane, pool := thumbnailDatabaseLane, backgroundDB()
	if live {
		lane = liveThumbnailDatabaseLane
		select {
		case lane <- struct{}{}:
			defer func() { <-lane }()
			return steps(liveDB())
		default:
		}
		if stats := pool.Stats(); stats.InUse < stats.MaxOpenConnections {
			select {
			case thumbnailDatabaseLane <- struct{}{}:
				defer func() { <-thumbnailDatabaseLane }()
				return steps(pool)
			default:
			}
		}
		pool = liveDB()
	}
	select {
	case lane <- struct{}{}:
	case <-waitCtx.Done():
		return fmt.Errorf("wait for the thumbnail database lane: %w", waitCtx.Err())
	}
	defer func() { <-lane }()
	return steps(pool)
}
