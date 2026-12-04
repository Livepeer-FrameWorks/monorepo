package datamigrate

import (
	"context"
	"errors"
	"fmt"
)

// Requirement is the cluster-side view of one catalog-declared data
// migration. Mirrors releases.DataMigrationRequirement so this package
// stays free of cli/internal imports — callers translate.
type Requirement struct {
	ID                    string
	Service               string
	IntroducedIn          string
	RequiredBeforePhase   string
	RequiredBeforeVersion string
}

// LiveStatus is what the cluster CLI receives when querying a service for
// one migration's state. Service is set so callers can format messages even
// when the service did not respond.
type LiveStatus struct {
	ID      string
	Service string

	// Status is the resolved JobState.Status, or "" when state could not be
	// retrieved (Reason is set in that case).
	Status Status

	// NotRegistered means the service binary responded but reported the id
	// is not in its compiled-in registry.
	NotRegistered bool

	// NotAdopted means the service binary does not support `data-migrations`
	// at all (no adoption of pkg/datamigrate).
	NotAdopted bool

	// FetchError is any non-recoverable transport/exec error.
	FetchError error

	// Host names the host the state was read from, when the source resolved one.
	Host string
}

// Reportable returns true when Status reflects retrieved state. False means
// the migration is unreportable (NotRegistered, NotAdopted, or FetchError) —
// every gate treats that as a blocker.
func (s LiveStatus) Reportable() bool {
	return s.FetchError == nil && !s.NotRegistered && !s.NotAdopted
}

// StateSource returns the live status of one (service, id) pair. The cluster
// CLI provides this; tests pass an in-memory fake. A nil return value with a
// nil error is invalid — callers should always populate Status, NotRegistered,
// NotAdopted, or FetchError.
type StateSource func(ctx context.Context, service, id string) LiveStatus

// Blocker is one entry in a refusal — a required migration that is not
// completed for whatever reason (pending, failed, unreportable).
type Blocker struct {
	Requirement Requirement
	Live        LiveStatus
	// Reason is a short human-readable explanation. Examples:
	// "pending", "failed: <msg>", "service binary has not adopted data-migrations".
	Reason string
}

// Unreadable reports whether the blocker exists because the migration's state could not be read, as opposed to state
// that was read and is not completed. Both block; only the wording and remedy differ.
func (b Blocker) Unreadable() bool {
	return b.Live.FetchError != nil
}

// readLiveStatus queries src for r and reports ctx's error when ctx ended before or during the query: a state read cut
// short by cancellation fails as a transport error, which must not be reported as a blocker.
func readLiveStatus(ctx context.Context, src StateSource, r Requirement) (LiveStatus, error) {
	if err := ctx.Err(); err != nil {
		return LiveStatus{}, err
	}
	live := src(ctx, r.Service, r.ID)
	if err := ctx.Err(); err != nil {
		return LiveStatus{}, err
	}
	return live, nil
}

// PreDeployBlockers returns every required PRIOR data migration that is not completed before deploying targetVersion.
// "Prior" is TARGET-RELATIVE and does NOT depend on the currently-running version: a requirement blocks when its
// RequiredBeforeVersion <= targetVersion (or, when unset, when targetVersion > IntroducedIn) AND IntroducedIn !=
// targetVersion. The requirement's own RequiredBeforeVersion window decides, checked against live migration state.
//
// All release-line comparisons are made on BASE versions (baseVersion strips any -rc/build suffix): a catalog
// requirement's IntroducedIn is a base release (e.g. v0.3.0), while the deploy target may be a canary of it
// (v0.3.0-rc1). Comparing raw would treat the RC as strictly below its own release and either mis-identify the target's
// own migration as prior (raw !=) or, in the phase gates, skip it entirely (final > RC). Normalizing both sides keeps
// this consistent with the catalog selection in CatalogRequirements, which already filters by base version.
//
// The pre-deploy gate cannot require a target-version data migration to be
// completed because completing it requires the target's code. Target data
// migrations are gated by PrePostdeployBlockers.
//
// An empty result with N declared requirements is honest: "N required
// migrations completed". An empty result with 0 declared requirements is
// also honest: "no required prior data migrations declared in this window."
// Callers must surface these distinctly.
//
// When ctx ends before every state is read, it returns ctx's error and no blockers.
func PreDeployBlockers(ctx context.Context, src StateSource, reqs []Requirement, targetVersion string, semverCompare func(a, b string) int, baseVersion func(v string) string) ([]Blocker, error) {
	if src == nil {
		return nil, errors.New("PreDeployBlockers: nil StateSource")
	}
	if semverCompare == nil {
		return nil, errors.New("PreDeployBlockers: nil semverCompare")
	}
	if baseVersion == nil {
		return nil, errors.New("PreDeployBlockers: nil baseVersion")
	}
	var out []Blocker
	for _, r := range PreDeployRequirements(reqs, targetVersion, semverCompare, baseVersion) {
		live, err := readLiveStatus(ctx, src, r)
		if err != nil {
			return nil, err
		}
		if blocker, blocked := classify(r, live); blocked {
			out = append(out, blocker)
		}
	}
	return out, nil
}

// PreDeployRequirements returns, in order, the requirements of reqs whose live state PreDeployBlockers reads for
// targetVersion: the prior data migrations that must be completed before it deploys. A caller that reads live state
// ahead of the gate uses it to read exactly the states the gate will ask for.
func PreDeployRequirements(reqs []Requirement, targetVersion string, semverCompare func(a, b string) int, baseVersion func(v string) string) []Requirement {
	targetBase := baseVersion(targetVersion)
	var selected []Requirement
	for _, r := range reqs {
		introBase := baseVersion(r.IntroducedIn)
		// Exclude unversioned requirements and the target's OWN release-line migration (its postdeploy runs after the
		// deploy; PrePostdeployBlockers gates it). Base-normalized so an RC target excludes its own final release.
		if introBase == "" || introBase == targetBase {
			continue
		}

		// RequiredBeforeVersion gate: if set, only block when target is at or
		// past that version. If unset, treat as "blocks anything past
		// IntroducedIn", which means pre-deploy of any later release.
		rbv := r.RequiredBeforeVersion
		if rbv == "" {
			// Default: required before the next release after IntroducedIn,
			// which we approximate as "any target > IntroducedIn".
			if semverCompare(targetBase, introBase) <= 0 {
				continue
			}
		} else if semverCompare(targetBase, baseVersion(rbv)) < 0 {
			continue
		}
		selected = append(selected, r)
	}
	return selected
}

// PrePostdeployBlockers returns every required TARGET-version data migration
// (RequiredBeforePhase = "postdeploy") that is not completed. Used to gate
// `cluster migrate --phase postdeploy --to-version vT`. Same fail-closed
// semantics as PreDeployBlockers.
func PrePostdeployBlockers(ctx context.Context, src StateSource, reqs []Requirement, targetVersion string, semverCompare func(a, b string) int, baseVersion func(v string) string) ([]Blocker, error) {
	return PrePhaseBlockers(ctx, src, reqs, "postdeploy", targetVersion, semverCompare, baseVersion)
}

// PrePhaseBlockers returns every required data migration for phase whose
// introduced version is at or before targetVersion and whose live state is not
// completed. Used before postdeploy and contract SQL phases. Versions compare
// on their BASE (see PreDeployBlockers) so a canary/RC target still gates its
// own release's postdeploy/contract migration (a raw final > RC would skip it).
// When ctx ends before every state is read, it returns ctx's error and no blockers.
func PrePhaseBlockers(ctx context.Context, src StateSource, reqs []Requirement, phase, targetVersion string, semverCompare func(a, b string) int, baseVersion func(v string) string) ([]Blocker, error) {
	if src == nil {
		return nil, errors.New("PrePhaseBlockers: nil StateSource")
	}
	if semverCompare == nil {
		return nil, errors.New("PrePhaseBlockers: nil semverCompare")
	}
	if baseVersion == nil {
		return nil, errors.New("PrePhaseBlockers: nil baseVersion")
	}
	if phase == "" {
		return nil, errors.New("PrePhaseBlockers: empty phase")
	}
	var out []Blocker
	for _, r := range PrePhaseRequirements(reqs, phase, targetVersion, semverCompare, baseVersion) {
		live, err := readLiveStatus(ctx, src, r)
		if err != nil {
			return nil, err
		}
		if blocker, blocked := classify(r, live); blocked {
			out = append(out, blocker)
		}
	}
	return out, nil
}

// PrePhaseRequirements returns, in order, the requirements of reqs whose live state PrePhaseBlockers reads for phase
// and targetVersion. See PreDeployRequirements.
func PrePhaseRequirements(reqs []Requirement, phase, targetVersion string, semverCompare func(a, b string) int, baseVersion func(v string) string) []Requirement {
	targetBase := baseVersion(targetVersion)
	var selected []Requirement
	for _, r := range reqs {
		if r.RequiredBeforePhase != phase {
			continue
		}
		if semverCompare(baseVersion(r.IntroducedIn), targetBase) > 0 {
			continue
		}
		selected = append(selected, r)
	}
	return selected
}

func classify(r Requirement, live LiveStatus) (Blocker, bool) {
	switch {
	case live.FetchError != nil:
		where := ""
		if live.Host != "" {
			where = " on " + live.Host
		}
		return Blocker{Requirement: r, Live: live, Reason: fmt.Sprintf("state could not be read%s: %v", where, live.FetchError)}, true
	case live.NotAdopted:
		return Blocker{Requirement: r, Live: live, Reason: "service binary has not adopted data-migrations"}, true
	case live.NotRegistered:
		return Blocker{Requirement: r, Live: live, Reason: "declared in catalog but not registered in service binary"}, true
	case live.Status == StatusCompleted:
		return Blocker{}, false
	case live.Status == "":
		return Blocker{Requirement: r, Live: live, Reason: "no live state reported"}, true
	default:
		return Blocker{Requirement: r, Live: live, Reason: string(live.Status)}, true
	}
}
