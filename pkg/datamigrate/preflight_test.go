package datamigrate

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// trivialSemver compares vMAJ.MIN.PAT lexicographically (after a length pad)
// — only used in tests; the real catalog supplies releases.CompareSemver.
func trivialSemver(a, b string) int {
	if a == b {
		return 0
	}
	if a < b {
		return -1
	}
	return 1
}

// trivialBase strips any -rc/build suffix, mirroring releases.BaseVersion for
// tests. The real catalog supplies releases.BaseVersion.
func trivialBase(v string) string {
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		return v[:i]
	}
	return v
}

func staticSource(t *testing.T, statuses map[string]LiveStatus) StateSource {
	t.Helper()
	return func(_ context.Context, service, id string) LiveStatus {
		if got, ok := statuses[service+"."+id]; ok {
			return got
		}
		return LiveStatus{ID: id, Service: service, NotAdopted: true}
	}
}

func TestPreDeployBlockers_EmptyRequirements(t *testing.T) {
	got, err := PreDeployBlockers(context.Background(), staticSource(t, nil), nil, "v0.5.0", trivialSemver, trivialBase)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 0 {
		t.Errorf("empty reqs must yield zero blockers; got %d", len(got))
	}
}

func TestPreDeployBlockers_PriorPendingBlocks(t *testing.T) {
	reqs := []Requirement{
		{ID: "m1", Service: "purser", IntroducedIn: "v0.4.0", RequiredBeforeVersion: "v0.5.0", RequiredBeforePhase: "postdeploy"},
	}
	src := staticSource(t, map[string]LiveStatus{
		"purser.m1": {ID: "m1", Service: "purser", Status: StatusPending},
	})
	got, err := PreDeployBlockers(context.Background(), src, reqs, "v0.5.0", trivialSemver, trivialBase)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d blockers, want 1", len(got))
	}
	if !strings.Contains(got[0].Reason, "pending") {
		t.Errorf("reason should mention pending: %v", got[0].Reason)
	}
}

func TestPreDeployBlockers_PriorCompletedPasses(t *testing.T) {
	reqs := []Requirement{
		{ID: "m1", Service: "purser", IntroducedIn: "v0.4.0", RequiredBeforeVersion: "v0.5.0"},
	}
	src := staticSource(t, map[string]LiveStatus{
		"purser.m1": {ID: "m1", Service: "purser", Status: StatusCompleted},
	})
	got, err := PreDeployBlockers(context.Background(), src, reqs, "v0.5.0", trivialSemver, trivialBase)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 0 {
		t.Errorf("completed prior must not block; got %d blockers", len(got))
	}
}

func TestPreDeployBlockers_NotAdoptedBlocks(t *testing.T) {
	reqs := []Requirement{
		{ID: "m1", Service: "purser", IntroducedIn: "v0.4.0", RequiredBeforeVersion: "v0.5.0"},
	}
	// staticSource fallback returns NotAdopted for unknown ids.
	got, err := PreDeployBlockers(context.Background(), staticSource(t, nil), reqs, "v0.5.0", trivialSemver, trivialBase)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 1 || !strings.Contains(got[0].Reason, "not adopted") {
		t.Errorf("expected NotAdopted blocker, got %+v", got)
	}
}

func TestPreDeployBlockers_NotRegisteredBlocks(t *testing.T) {
	reqs := []Requirement{
		{ID: "m1", Service: "purser", IntroducedIn: "v0.4.0", RequiredBeforeVersion: "v0.5.0"},
	}
	src := staticSource(t, map[string]LiveStatus{
		"purser.m1": {ID: "m1", Service: "purser", NotRegistered: true},
	})
	got, err := PreDeployBlockers(context.Background(), src, reqs, "v0.5.0", trivialSemver, trivialBase)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 1 || !strings.Contains(got[0].Reason, "not registered") {
		t.Errorf("expected NotRegistered blocker, got %+v", got)
	}
}

func TestPreDeployBlockers_FetchErrorBlocks(t *testing.T) {
	reqs := []Requirement{
		{ID: "m1", Service: "purser", IntroducedIn: "v0.4.0", RequiredBeforeVersion: "v0.5.0"},
	}
	src := staticSource(t, map[string]LiveStatus{
		"purser.m1": {ID: "m1", Service: "purser", FetchError: errors.New("ssh died")},
	})
	got, err := PreDeployBlockers(context.Background(), src, reqs, "v0.5.0", trivialSemver, trivialBase)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 1 || !strings.Contains(got[0].Reason, "ssh died") {
		t.Errorf("expected fetch-error blocker, got %+v", got)
	}
}

func TestPreDeployBlockers_TargetMigrationsExcluded(t *testing.T) {
	// A migration introduced IN the target version is the postdeploy gate's
	// concern, not the pre-deploy gate's.
	reqs := []Requirement{
		{ID: "target", Service: "purser", IntroducedIn: "v0.5.0"},
	}
	got, err := PreDeployBlockers(context.Background(), staticSource(t, nil), reqs, "v0.5.0", trivialSemver, trivialBase)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 0 {
		t.Errorf("target-version migrations must not appear in pre-deploy; got %d", len(got))
	}
}

// A caller that reads state ahead of the gate must read exactly the states the gate asks for: the selection and the
// gate's own reads may not drift apart.
func TestPreDeployRequirements_AreExactlyTheStatesTheGateReads(t *testing.T) {
	reqs := []Requirement{
		{ID: "prior", Service: "purser", IntroducedIn: "v0.4.0"},
		{ID: "unversioned", Service: "purser"},
		{ID: "target", Service: "purser", IntroducedIn: "v0.5.0"},
		{ID: "not-yet-required", Service: "commodore", IntroducedIn: "v0.4.0", RequiredBeforeVersion: "v0.6.0"},
		{ID: "required-now", Service: "commodore", IntroducedIn: "v0.3.0", RequiredBeforeVersion: "v0.5.0"},
		{ID: "later-release", Service: "commodore", IntroducedIn: "v0.6.0"},
	}
	var read []string
	src := func(_ context.Context, service, id string) LiveStatus {
		read = append(read, service+"."+id)
		return LiveStatus{ID: id, Service: service, Status: StatusCompleted}
	}
	if _, err := PreDeployBlockers(context.Background(), src, reqs, "v0.5.0-rc2", trivialSemver, trivialBase); err != nil {
		t.Fatalf("err = %v", err)
	}
	var selected []string
	for _, r := range PreDeployRequirements(reqs, "v0.5.0-rc2", trivialSemver, trivialBase) {
		selected = append(selected, r.Service+"."+r.ID)
	}
	want := []string{"purser.prior", "commodore.required-now"}
	if strings.Join(selected, ",") != strings.Join(want, ",") {
		t.Errorf("selected = %v, want %v", selected, want)
	}
	if strings.Join(read, ",") != strings.Join(selected, ",") {
		t.Errorf("the gate read %v but the selection is %v", read, selected)
	}
}

func TestPrePostdeployBlockers_TargetPendingBlocks(t *testing.T) {
	reqs := []Requirement{
		{ID: "m1", Service: "purser", IntroducedIn: "v0.5.0", RequiredBeforePhase: "postdeploy"},
	}
	src := staticSource(t, map[string]LiveStatus{
		"purser.m1": {ID: "m1", Service: "purser", Status: StatusPending},
	})
	got, err := PrePostdeployBlockers(context.Background(), src, reqs, "v0.5.0", trivialSemver, trivialBase)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 1 {
		t.Errorf("got %d blockers, want 1", len(got))
	}
}

func TestPrePostdeployBlockers_NonPostdeployIgnored(t *testing.T) {
	reqs := []Requirement{
		{ID: "m1", Service: "purser", IntroducedIn: "v0.5.0", RequiredBeforePhase: "contract"},
	}
	got, err := PrePostdeployBlockers(context.Background(), staticSource(t, nil), reqs, "v0.5.0", trivialSemver, trivialBase)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 0 {
		t.Errorf("non-postdeploy requirements must not appear; got %d", len(got))
	}
}

func TestPrePhaseBlockers_ContractPendingBlocks(t *testing.T) {
	reqs := []Requirement{
		{ID: "m1", Service: "purser", IntroducedIn: "v0.5.0", RequiredBeforePhase: "contract"},
	}
	src := staticSource(t, map[string]LiveStatus{
		"purser.m1": {ID: "m1", Service: "purser", Status: StatusPending},
	})
	got, err := PrePhaseBlockers(context.Background(), src, reqs, "contract", "v0.5.0", trivialSemver, trivialBase)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 1 {
		t.Errorf("got %d blockers, want 1", len(got))
	}
}

// TestPrePhaseBlockers_RCTargetGatesOwnRelease pins the base-version fix: a
// requirement introduced in the FINAL release (v0.5.0) must still gate the
// postdeploy/contract phase when the deploy target is a CANARY of that release
// (v0.5.0-rc1). A raw comparison would drop it because final > RC.
func TestPrePhaseBlockers_RCTargetGatesOwnRelease(t *testing.T) {
	reqs := []Requirement{
		{ID: "m1", Service: "purser", IntroducedIn: "v0.5.0", RequiredBeforePhase: "postdeploy"},
	}
	src := staticSource(t, map[string]LiveStatus{
		"purser.m1": {ID: "m1", Service: "purser", Status: StatusPending},
	})
	got, err := PrePhaseBlockers(context.Background(), src, reqs, "postdeploy", "v0.5.0-rc1", trivialSemver, trivialBase)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("RC target must gate its own release's postdeploy migration; got %d blockers", len(got))
	}
}

// TestPreDeployBlockers_RCTargetExcludesOwnRelease is the pre-deploy mirror: a
// requirement introduced in the target's own release line is the postdeploy
// gate's concern, so it must NOT appear as a prior blocker even when the target
// is a canary (v0.5.0-rc1) whose raw string differs from IntroducedIn (v0.5.0).
func TestPreDeployBlockers_RCTargetExcludesOwnRelease(t *testing.T) {
	reqs := []Requirement{
		{ID: "m1", Service: "purser", IntroducedIn: "v0.5.0"},
	}
	got, err := PreDeployBlockers(context.Background(), staticSource(t, nil), reqs, "v0.5.0-rc1", trivialSemver, trivialBase)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("target-line migration must not be a prior pre-deploy blocker for its own RC; got %d", len(got))
	}
}

func TestBlockersRejectNilSource(t *testing.T) {
	if _, err := PreDeployBlockers(context.Background(), nil, nil, "", trivialSemver, trivialBase); err == nil {
		t.Error("nil StateSource must error")
	}
	if _, err := PrePostdeployBlockers(context.Background(), nil, nil, "", trivialSemver, trivialBase); err == nil {
		t.Error("nil StateSource must error")
	}
	if _, err := PrePhaseBlockers(context.Background(), nil, nil, "contract", "", trivialSemver, trivialBase); err == nil {
		t.Error("nil StateSource must error")
	}
}

func TestBlockersRejectNilCompare(t *testing.T) {
	src := staticSource(t, nil)
	if _, err := PreDeployBlockers(context.Background(), src, nil, "", nil, trivialBase); err == nil {
		t.Error("nil semverCompare must error")
	}
	if _, err := PrePostdeployBlockers(context.Background(), src, nil, "", nil, trivialBase); err == nil {
		t.Error("nil semverCompare must error")
	}
	if _, err := PrePhaseBlockers(context.Background(), src, nil, "contract", "", nil, trivialBase); err == nil {
		t.Error("nil semverCompare must error")
	}
}

func TestBlockersRejectNilBase(t *testing.T) {
	src := staticSource(t, nil)
	if _, err := PreDeployBlockers(context.Background(), src, nil, "", trivialSemver, nil); err == nil {
		t.Error("nil baseVersion must error")
	}
	if _, err := PrePostdeployBlockers(context.Background(), src, nil, "", trivialSemver, nil); err == nil {
		t.Error("nil baseVersion must error")
	}
	if _, err := PrePhaseBlockers(context.Background(), src, nil, "contract", "", trivialSemver, nil); err == nil {
		t.Error("nil baseVersion must error")
	}
}

// TestLiveStatusReportable pins the classifier every gate consults to decide
// whether a migration's state was actually retrieved. Only a clean response
// (no FetchError, registered, adopted) is reportable; each of the three
// failure flags independently makes it unreportable so the gate treats it as a
// blocker rather than silently passing on absent state. The resolved Status
// value is irrelevant to reportability — only retrievability is.
func TestLiveStatusReportable(t *testing.T) {
	cases := []struct {
		name string
		live LiveStatus
		want bool
	}{
		{"clean response is reportable", LiveStatus{ID: "m1", Service: "svc"}, true},
		{"fetch error is unreportable", LiveStatus{FetchError: errors.New("dial timeout")}, false},
		{"not registered is unreportable", LiveStatus{NotRegistered: true}, false},
		{"not adopted is unreportable", LiveStatus{NotAdopted: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.live.Reportable(); got != tc.want {
				t.Fatalf("Reportable() = %v, want %v", got, tc.want)
			}
		})
	}
}

// interruptedSource reports what the SSH state source returns when the operator's interrupt kills the ssh child: a
// transport error, read under a context that has ended.
func interruptedSource(cancel context.CancelFunc) StateSource {
	return func(_ context.Context, service, id string) LiveStatus {
		cancel()
		return LiveStatus{ID: id, Service: service, FetchError: errors.New("ssh run: Process exited with status 255")}
	}
}

func TestPreDeployBlockers_CanceledContextReturnsError(t *testing.T) {
	reqs := []Requirement{
		{ID: "m1", Service: "quartermaster", IntroducedIn: "v0.4.0", RequiredBeforeVersion: "v0.5.0"},
		{ID: "m2", Service: "purser", IntroducedIn: "v0.4.0", RequiredBeforeVersion: "v0.5.0"},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got, err := PreDeployBlockers(ctx, interruptedSource(cancel), reqs, "v0.5.0", trivialSemver, trivialBase)
	if !errors.Is(err, context.Canceled) || len(got) != 0 {
		t.Fatalf("blockers = %+v, err = %v; an interrupted read must return the context error, not blockers", got, err)
	}
}

func TestPrePostdeployBlockers_CanceledContextReturnsError(t *testing.T) {
	reqs := []Requirement{
		{ID: "m1", Service: "quartermaster", IntroducedIn: "v0.5.0", RequiredBeforePhase: "postdeploy"},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got, err := PrePostdeployBlockers(ctx, interruptedSource(cancel), reqs, "v0.5.0", trivialSemver, trivialBase)
	if !errors.Is(err, context.Canceled) || len(got) != 0 {
		t.Fatalf("blockers = %+v, err = %v; an interrupted read must return the context error, not blockers", got, err)
	}
}

// TestPreDeployBlockers_FetchErrorReasonSaysUnreadable pins that a blocker caused by an unreadable state says so and
// names the host, rather than reading like a migration that is not completed.
func TestPreDeployBlockers_FetchErrorReasonSaysUnreadable(t *testing.T) {
	reqs := []Requirement{
		{ID: "m1", Service: "quartermaster", IntroducedIn: "v0.4.0", RequiredBeforeVersion: "v0.5.0"},
	}
	src := staticSource(t, map[string]LiveStatus{
		"quartermaster.m1": {ID: "m1", Service: "quartermaster", Host: "ctrl-1", FetchError: errors.New("ssh run: dial timeout")},
	})
	got, err := PreDeployBlockers(context.Background(), src, reqs, "v0.5.0", trivialSemver, trivialBase)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 1 || !got[0].Unreadable() || got[0].Reason != "state could not be read on ctrl-1: ssh run: dial timeout" {
		t.Fatalf("blockers = %+v; want one unreadable blocker naming the host and error", got)
	}
}
