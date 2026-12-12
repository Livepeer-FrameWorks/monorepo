package hostprofile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/edgehostprofile"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

type helmsmanFixture struct {
	t      *testing.T
	dir    string
	spool  string
	status string
	now    time.Time
}

func newHelmsmanFixture(t *testing.T, goos string) *helmsmanFixture {
	t.Helper()
	dir := t.TempDir()
	f := &helmsmanFixture{t: t, dir: dir, spool: SpoolPath(filepath.Join(dir, "state")), status: filepath.Join(dir, "status", "status.json"), now: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)}
	t.Cleanup(ConfigureForTest(f.spool, f.status, goos, func() time.Time { return f.now }))
	return f
}

func (f *helmsmanFixture) helperStatus(status HelperStatus) {
	f.t.Helper()
	if status.UpdatedAt.IsZero() {
		status.UpdatedAt = f.now
	}
	if err := writeStatus(f.status, status); err != nil {
		f.t.Fatal(err)
	}
}

func profileRevision(revision uint32) *ipcpb.EdgeHostProfile {
	p := edgehostprofile.Desired()
	p.Revision = revision
	return p
}

func TestCurrentStatusReportsAMissingHelperAsUnsupported(t *testing.T) {
	f := newHelmsmanFixture(t, "linux")
	if _, err := HandleProfile(profileRevision(1), "foghorn.example"); err != nil {
		t.Fatal(err)
	}
	status := CurrentStatus()
	if status.GetState() != ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_UNSUPPORTED || status.GetReason() != "helper_missing" || status.GetDesiredRevision() != 1 {
		t.Fatalf("status = %+v", status)
	}
	if !strings.Contains(status.GetDetail(), "frameworks edge provision") {
		t.Errorf("detail does not name the bootstrap: %q", status.GetDetail())
	}
	if _, err := os.Stat(f.spool); err != nil {
		t.Fatalf("the profile is not spooled for the helper a later bootstrap installs: %v", err)
	}
}

func TestCurrentStatusOnMacOSIsUnsupported(t *testing.T) {
	newHelmsmanFixture(t, "darwin")
	status := CurrentStatus()
	if status.GetState() != ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_UNSUPPORTED || status.GetReason() != "unsupported_os" {
		t.Fatalf("status = %+v", status)
	}
}

func TestCurrentStatusFollowsTheHelper(t *testing.T) {
	for name, tc := range map[string]struct {
		spool      uint32
		helper     HelperStatus
		age        time.Duration
		wantState  ipcpb.EdgeHostProfileState
		wantReason string
	}{
		"nothing received yet":      {helper: HelperStatus{Result: ResultIdle}, wantState: ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_PENDING},
		"applied":                   {spool: 2, helper: HelperStatus{Result: ResultApplied, AppliedRevision: 2, AttemptedRevision: 2}, wantState: ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_APPLIED},
		"helper not run yet":        {spool: 2, helper: HelperStatus{Result: ResultApplied, AppliedRevision: 1, AttemptedRevision: 1}, wantState: ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_PENDING},
		"helper not run for 3 min":  {spool: 2, age: 3 * time.Minute, helper: HelperStatus{Result: ResultApplied, AppliedRevision: 1, AttemptedRevision: 1}, wantState: ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_PENDING, wantReason: "helper_stalled"},
		"helper failed the revison": {spool: 2, helper: HelperStatus{Result: ResultFailed, Reason: "resolution_failed", AppliedRevision: 1, AttemptedRevision: 2}, wantState: ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_FAILED, wantReason: "resolution_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHelmsmanFixture(t, "linux")
			if tc.spool > 0 {
				if _, err := HandleProfile(profileRevision(tc.spool), ""); err != nil {
					t.Fatal(err)
				}
			}
			f.now = f.now.Add(tc.age)
			tc.helper.UpdatedAt = f.now.Add(-tc.age - time.Second)
			if tc.age == 0 {
				tc.helper.UpdatedAt = f.now.Add(time.Second)
			}
			f.helperStatus(tc.helper)
			status := CurrentStatus()
			if status.GetState() != tc.wantState || status.GetReason() != tc.wantReason {
				t.Fatalf("status = %+v, want %s %q", status, tc.wantState, tc.wantReason)
			}
			if status.GetDesiredRevision() != tc.spool || status.GetAppliedRevision() != tc.helper.AppliedRevision {
				t.Fatalf("revisions = desired %d applied %d", status.GetDesiredRevision(), status.GetAppliedRevision())
			}
		})
	}
}

func TestHandleProfileNeverMovesBackAndRetriesAFailureHourly(t *testing.T) {
	f := newHelmsmanFixture(t, "linux")
	if changed, err := HandleProfile(profileRevision(3), "foghorn.example"); err != nil || !changed {
		t.Fatalf("first profile: changed=%v err=%v", changed, err)
	}
	// An older Foghorn replica sends revision 2.
	if changed, err := HandleProfile(profileRevision(2), "foghorn.example"); err != nil || changed {
		t.Fatalf("older revision: changed=%v err=%v", changed, err)
	}
	if got := CurrentStatus().GetDesiredRevision(); got != 3 {
		t.Fatalf("desired revision %d after an older profile, want 3", got)
	}
	// The same revision again changes nothing while the helper has not failed it.
	if changed, _ := HandleProfile(profileRevision(3), "foghorn.example"); changed {
		t.Fatal("the same profile rewrote the spool")
	}
	f.helperStatus(HelperStatus{Result: ResultFailed, Reason: "resolution_failed", AttemptedRevision: 3})
	if changed, _ := HandleProfile(profileRevision(3), "foghorn.example"); !changed {
		t.Fatal("a failed revision was not handed to the helper again")
	}
	f.now = f.now.Add(10 * time.Minute)
	if changed, _ := HandleProfile(profileRevision(3), "foghorn.example"); changed {
		t.Fatal("a failed revision was retried within the hour")
	}
	f.now = f.now.Add(time.Hour)
	if changed, _ := HandleProfile(profileRevision(3), "foghorn.example"); !changed {
		t.Fatal("a failed revision was not retried after an hour")
	}
}

func TestHandleProfileRefusesAnInvalidProfileAndReportsIt(t *testing.T) {
	newHelmsmanFixture(t, "linux")
	invalid := profileRevision(4)
	invalid.ReservedPorts = []uint32{443, 80}
	if changed, err := HandleProfile(invalid, ""); err == nil || changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	status := CurrentStatus()
	if status.GetState() != ipcpb.EdgeHostProfileState_EDGE_HOST_PROFILE_STATE_FAILED || status.GetReason() != "invalid_profile" || status.GetDesiredRevision() != 4 {
		t.Fatalf("status = %+v", status)
	}
}
