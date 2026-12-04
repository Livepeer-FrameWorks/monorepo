package control

import (
	"context"
	"errors"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/streamident"
)

type dvrWriterBindingKey struct{}

var errStaleDVRWriter = errors.New("recording report belongs to a previous source writer")

func dvrWriterReportContext(ctx context.Context, runtime string) context.Context {
	return context.WithValue(ctx, dvrWriterBindingKey{}, runtime)
}

func dvrWriterReportMatches(ctx context.Context, expected string) bool {
	if _, isolated := streamident.ParseRuntimeBinding(expected); !isolated {
		return true
	}
	reported, nodeReport := ctx.Value(dvrWriterBindingKey{}).(string)
	return !nodeReport || reported == expected
}

// dvrStopReportMatches fences a stop report against the recording's writer binding. The fence
// protects a live replacement writer from its predecessor's report, so it applies only while the
// recording is active: a terminal recording has no writer left, and its owner's report only
// releases a retained stop obligation. While the control plane is stopping the recording, the
// runtime of an unacknowledged handoff is accepted too: the owner never confirmed writing under
// the new binding, so the previous runtime is the writer it ran and its report answers the stop.
func dvrStopReportMatches(ctx context.Context, prior foghorndb.LockDVRFinalizationPriorRow) bool {
	switch prior.Status {
	case "requested", "starting", "recording", "stopping", "finalizing":
	default:
		return true
	}
	if dvrWriterReportMatches(ctx, prior.SourceRuntimeName) {
		return true
	}
	if prior.DispatchState != "stop_pending" || prior.PreviousSourceRuntimeName == "" {
		return false
	}
	reported, nodeReport := ctx.Value(dvrWriterBindingKey{}).(string)
	return nodeReport && reported == prior.PreviousSourceRuntimeName
}
