package mist

import (
	"strconv"
	"strings"
	"time"
)

// LiveClipWindow is how far back Mist's live buffer reaches by default.
const LiveClipWindow = 120 * time.Second

// ClipSourceExpiresParam is the Unix time at which the start of a clip's range
// leaves its source. It is absent when the source keeps its media.
const ClipSourceExpiresParam = "source_expires_unix"

// ClipCutNodeParam is the node that was last assigned a clip of expiring
// media. It keeps the clip's cut for later attempts.
const ClipCutNodeParam = "cut_node_id"

// ClipSourceExpires reports whether a processing job's params name a clip
// source that loses the clip's range as time passes: the live buffer and the
// rolling DVR window. Such a clip takes no processing slot: the node bounds its
// cut and its publish apart from other jobs. A finalized chapter keeps its
// media, so its clip waits like any other job.
func ClipSourceExpires(params map[string]string) bool {
	switch strings.TrimSpace(params["source_kind"]) {
	case "live", "dvr_rolling":
		return strings.TrimSpace(params["source_stream_name"]) != ""
	default:
		return false
	}
}

// ClipSourceExpiresAt returns when the start of the clip's range leaves its
// source, for a source that expires (ClipSourceExpires). The time is zero when
// the source has no known limit.
func ClipSourceExpiresAt(params map[string]string) (time.Time, bool) {
	if !ClipSourceExpires(params) {
		return time.Time{}, false
	}
	if at, err := strconv.ParseInt(strings.TrimSpace(params[ClipSourceExpiresParam]), 10, 64); err == nil && at > 0 {
		return time.Unix(at, 0), true
	}
	start, err := strconv.ParseInt(strings.TrimSpace(params["source_start_unix"]), 10, 64)
	if strings.TrimSpace(params["source_kind"]) == "live" && err == nil && start > 0 {
		return time.Unix(start, 0).Add(LiveClipWindow), true
	}
	return time.Time{}, true
}
