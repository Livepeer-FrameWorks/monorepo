package hostprofile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/edgehostprofile"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/proto"
)

const (
	// helperStallAfter is how long a spooled revision may wait for the
	// helper before Helmsman reports the helper as stalled.
	helperStallAfter = 2 * time.Minute
	// failedRetryEvery spaces Helmsman's rewrites of a spool whose revision
	// the helper failed, which start the helper again.
	failedRetryEvery = time.Hour
)

type helmsmanState struct {
	sync.Mutex
	spoolPath  string
	statusPath string
	goos       string
	now        func() time.Time
	// rejected is the newest profile Helmsman refused before spooling it.
	rejected *ipcpb.EdgeHostProfileStatus
	// lastRetry is when Helmsman last rewrote the spool of a failed revision.
	lastRetry time.Time
}

var helmsman = &helmsmanState{statusPath: DefaultStatusPath, goos: runtime.GOOS, now: time.Now}

// Configure sets the spool under Helmsman's state directory.
func Configure(stateDir string) {
	helmsman.Lock()
	defer helmsman.Unlock()
	helmsman.spoolPath = ""
	if stateDir != "" {
		helmsman.spoolPath = SpoolPath(stateDir)
	}
}

// ConfigureForTest replaces the paths, platform and clock, and returns a
// function that restores them.
func ConfigureForTest(spoolPath, statusPath, goos string, now func() time.Time) func() {
	helmsman.Lock()
	prevSpool, prevStatus, prevOS, prevNow, prevRejected, prevRetry := helmsman.spoolPath, helmsman.statusPath, helmsman.goos, helmsman.now, helmsman.rejected, helmsman.lastRetry
	helmsman.spoolPath, helmsman.statusPath, helmsman.goos, helmsman.now, helmsman.rejected, helmsman.lastRetry = spoolPath, statusPath, goos, now, nil, time.Time{}
	helmsman.Unlock()
	return func() {
		helmsman.Lock()
		helmsman.spoolPath, helmsman.statusPath, helmsman.goos, helmsman.now, helmsman.rejected, helmsman.lastRetry = prevSpool, prevStatus, prevOS, prevNow, prevRejected, prevRetry
		helmsman.Unlock()
	}
}

// HandleProfile spools a profile Foghorn sent for the helper. It returns
// whether the spool changed. A profile older than the spooled one is ignored,
// so a node never moves back when an older Foghorn replica sends its
// profile. The same revision is spooled again only to retry one the helper
// failed, at most once every failedRetryEvery.
func HandleProfile(profile *ipcpb.EdgeHostProfile, checkName string) (bool, error) {
	helmsman.Lock()
	defer helmsman.Unlock()
	if err := edgehostprofile.Validate(profile); err != nil {
		helmsman.rejected = &ipcpb.EdgeHostProfileStatus{
			DesiredRevision: profile.GetRevision(),
			State:           ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_FAILED,
			Reason:          "invalid_profile",
			Detail:          err.Error(),
			UpdatedAtUnix:   helmsman.now().Unix(),
		}
		return false, err
	}
	helmsman.rejected = nil
	if helmsman.spoolPath == "" {
		return false, errors.New("no state directory for the host profile spool")
	}
	current, spool, err := readSpool(helmsman.spoolPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		// An unreadable spool is replaced by the profile Foghorn sent.
	case current.GetRevision() > profile.GetRevision():
		return false, nil
	case proto.Equal(current, profile) && spool.ResolveCheckName == checkName:
		if !helmsman.retryDue(profile.GetRevision()) {
			return false, nil
		}
		helmsman.lastRetry = helmsman.now()
	}
	data, err := encodeSpool(profile, checkName, helmsman.now())
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(helmsman.spoolPath), 0o700); err != nil {
		return false, err
	}
	if err := writeAtomic(helmsman.spoolPath, data, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

// retryDue reports whether the helper failed revision and the last retry is
// old enough for another.
func (h *helmsmanState) retryDue(revision uint32) bool {
	status, err := readHelperStatus(h.statusPath)
	if err != nil || status.Result != ResultFailed || status.AttemptedRevision != revision || status.AppliedRevision >= revision {
		return false
	}
	return h.lastRetry.IsZero() || h.now().Sub(h.lastRetry) >= failedRetryEvery
}

// CurrentStatus is the status every node report carries.
func CurrentStatus() *ipcpb.EdgeHostProfileStatus {
	helmsman.Lock()
	defer helmsman.Unlock()
	now := helmsman.now()
	if helmsman.rejected != nil {
		return proto.CloneOf(helmsman.rejected)
	}
	out := &ipcpb.EdgeHostProfileStatus{UpdatedAtUnix: now.Unix()}
	var spool Spool
	if helmsman.spoolPath != "" {
		profile, s, err := readSpool(helmsman.spoolPath)
		switch {
		case err == nil:
			out.DesiredRevision, spool = profile.GetRevision(), s
		case !errors.Is(err, os.ErrNotExist):
			out.State, out.Reason, out.Detail = ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_FAILED, "invalid_spool", err.Error()
			return out
		}
	}
	if helmsman.goos != "linux" {
		out.State, out.Reason = ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_UNSUPPORTED, "unsupported_os"
		out.Detail = helmsman.goos + " edges have no host profile helper"
		return out
	}
	status, err := readHelperStatus(helmsman.statusPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		out.State, out.Reason = ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_UNSUPPORTED, "helper_missing"
		out.Detail = fmt.Sprintf("no host profile helper on this edge (%s missing); `frameworks edge provision` installs it once, later profiles arrive through Foghorn", helmsman.statusPath)
		return out
	case err != nil:
		out.State, out.Reason, out.Detail = ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_FAILED, "status_unreadable", err.Error()
		return out
	}
	out.AppliedRevision, out.HelperVersion = status.AppliedRevision, status.HelperVersion
	switch {
	case out.DesiredRevision == 0:
		out.State = ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_PENDING
		out.Detail = "no host profile received from Foghorn yet"
	case status.AppliedRevision >= out.DesiredRevision:
		out.State = ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_APPLIED
		out.Detail = status.Detail
	case status.Result == ResultFailed && status.AttemptedRevision == out.DesiredRevision && !status.UpdatedAt.Before(spool.WrittenAt):
		out.State, out.Reason, out.Detail = ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_FAILED, status.Reason, status.Detail
	default:
		out.State = ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_PENDING
		out.Detail = fmt.Sprintf("revision %d handed to the helper", out.DesiredRevision)
		if !spool.WrittenAt.IsZero() && now.Sub(spool.WrittenAt) > helperStallAfter && status.UpdatedAt.Before(spool.WrittenAt) {
			out.Reason = "helper_stalled"
			out.Detail = fmt.Sprintf("the helper has not run since revision %d was handed to it at %s (frameworks-host-profile.path not active?)", out.DesiredRevision, spool.WrittenAt.UTC().Format(time.RFC3339))
		}
	}
	return out
}
