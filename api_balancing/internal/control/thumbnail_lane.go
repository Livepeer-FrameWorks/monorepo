package control

import (
	"context"
	"fmt"
	"time"
)

// thumbnailDatabaseLane bounds how many background-pool connections thumbnail
// mints and completions use at once in this process, so a cell far from its
// database leader keeps connections for its other background jobs. A holder
// runs only database steps in it, never object-store requests.
var thumbnailDatabaseLane = make(chan struct{}, 5)

// liveThumbnailMintLaneWait is how long a live mint waits for the lane. A live
// stream asks again with its next sprite, so under overload new mints are
// dropped first and the uploads already under way can finish.
const liveThumbnailMintLaneWait = 3 * time.Second

// inThumbnailLane runs database steps in the lane, or returns the context's
// error when no place came free in time.
func inThumbnailLane(ctx context.Context, wait time.Duration, steps func() error) error {
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	select {
	case thumbnailDatabaseLane <- struct{}{}:
	case <-waitCtx.Done():
		return fmt.Errorf("wait for the thumbnail database lane: %w", waitCtx.Err())
	}
	defer func() { <-thumbnailDatabaseLane }()
	return steps()
}
