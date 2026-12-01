package cmd

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"frameworks/cli/internal/releases"
	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
)

// runningInstance is one platform service replica and the release its binary reports.
type runningInstance struct {
	Service string
	Host    string
	Version string
}

// serviceDetector reads what one host runs for a deploy name.
type serviceDetector interface {
	Detect(ctx context.Context, serviceName string) (*detect.ServiceState, error)
}

// Source-floor seams. Production reads the embedded catalog and detects over SSH; tests substitute a fixture catalog
// and a scripted fleet.
var (
	sourceFloorsDeclaredFn  = releases.SourceFloorsDeclared
	sourceFloorForFn        = releases.MinSourceVersionFor
	detectRunningVersionsFn = detectRunningVersions
	newServiceDetectorFn    = func(pool *ssh.Pool, host inventory.Host) serviceDetector {
		return detect.NewDetector(pool, host)
	}
)

// enforceSourceFloor refuses a move to `target` while any platform service replica runs a release outside the floor
// the catalog declares for that move. The running versions come from host detection, which is the observed-version
// authority for control-plane hosts; nothing is recorded. When no catalog release declares min_source_version the
// check reads nothing. A cluster verified for a target is not re-read for the next service in the same run.
func enforceSourceFloor(ctx context.Context, out io.Writer, rc *resolvedCluster, sshPool *ssh.Pool, target string) error {
	hasFloors := sourceFloorsDeclaredFn()
	if !hasFloors && releases.CompareSemver(target, purserImmutableInvoiceBoundary) >= 0 {
		return nil
	}
	if rc.sourceFloorVerifiedFor == target {
		return nil
	}
	fmt.Fprintf(out, "[source floor] reading the release every platform service replica runs before moving to %s\n", target)
	instances, err := detectRunningVersionsFn(ctx, out, sshPool, rc.Manifest)
	if interrupted := preflightInterrupted(ctx); interrupted != nil {
		return interrupted
	}
	if err != nil {
		return fmt.Errorf("[source floor] read running release versions: %w", err)
	}
	if !hasFloors {
		if err := purserTaxRollbackRefusal(instances, target); err != nil {
			return err
		}
		rc.sourceFloorVerifiedFor = target
		return nil
	}
	if err := sourceFloorRefusal(instances, target, sourceFloorForFn); err != nil {
		return err
	}
	floor, _ := sourceFloorForFn(target)
	if floor == "" {
		floor = "none"
	}
	fmt.Fprintf(out, "[source floor] %d running instance(s) are within the release floor for %s (min_source_version: %s).\n", len(instances), target, floor)
	rc.sourceFloorVerifiedFor = target
	return nil
}

// describeSourceFloor renders the source floor of a target for `upgrade plan`.
func describeSourceFloor(target string) string {
	if target == "" {
		return "unknown (target version unresolved)"
	}
	floor, known := sourceFloorForFn(target)
	switch {
	case !known:
		return fmt.Sprintf("unknown (%s is not in this CLI's release catalog)", target)
	case floor == "":
		return fmt.Sprintf("none; any declared release may move to %s", target)
	default:
		return fmt.Sprintf("every running replica must be on %s or later before moving to %s", floor, target)
	}
}

// sourceFloorRefusal checks every running instance against the move to target. Moving up from S to T requires
// S >= floor(T); moving down from S to T requires T >= floor(S), because the components of S assume what floor(S)
// guarantees and a rollback below it would break them. Versions are compared by release base, after stripping a
// `git describe` suffix. An instance whose version cannot be read as a release, or whose release is newer than this
// CLI's catalog, is refused because its floor cannot be evaluated.
func sourceFloorRefusal(instances []runningInstance, target string, floorFor func(string) (string, bool)) error {
	if err := purserTaxRollbackRefusal(instances, target); err != nil {
		return err
	}
	targetBase := releases.BaseVersion(target)
	targetFloor, known := floorFor(targetBase)
	if !known {
		return fmt.Errorf("[source floor] target %s is not declared in this CLI's release catalog; upgrade the frameworks CLI", target)
	}
	var problems []string
	for _, inst := range instances {
		where := fmt.Sprintf("%s on %s", inst.Service, inst.Host)
		base, ok := runningReleaseBase(inst.Version)
		if !ok {
			problems = append(problems, fmt.Sprintf("%s reports %q, which is not a release version; redeploy it from a release before moving to %s", where, inst.Version, target))
			continue
		}
		switch cmp := releases.CompareSemver(base, targetBase); {
		case cmp < 0:
			if targetFloor != "" && releases.CompareSemver(base, targetFloor) < 0 {
				problems = append(problems, fmt.Sprintf("%s runs %s, below min_source_version %s of %s; apply %s first", where, base, targetFloor, target, targetFloor))
			}
		case cmp > 0:
			runningFloor, runningKnown := floorFor(base)
			if !runningKnown {
				problems = append(problems, fmt.Sprintf("%s runs %s, which this CLI's release catalog does not declare; upgrade the frameworks CLI", where, base))
				continue
			}
			if runningFloor != "" && releases.CompareSemver(targetBase, runningFloor) < 0 {
				problems = append(problems, fmt.Sprintf("%s runs %s, whose min_source_version is %s; moving back to %s is not supported, roll back no further than %s", where, base, runningFloor, target, runningFloor))
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("[source floor] refusing to move the cluster to %s:\n  - %s", target, strings.Join(problems, "\n  - "))
}

// Before rc4, Purser adjusts issued invoice lines in place. Once the immutable
// invoice contract is installed, restoring that binary cannot safely bill them.
const purserImmutableInvoiceBoundary = "v0.3.14-rc4"

func purserTaxRollbackRefusal(instances []runningInstance, target string) error {
	blockers := findRollbackBlockers(instances, "purser", purserImmutableInvoiceBoundary, target)
	if len(blockers) == 0 {
		return nil
	}
	first := blockers[0]
	if first.release == "" {
		return fmt.Errorf("[source floor] cannot verify Purser's immutable invoice contract on %s from version %q; refusing downgrade", first.Host, first.Version)
	}
	return fmt.Errorf("[source floor] purser on %s runs %s with immutable issued invoices; moving to %s is unsupported, recover forward or restore no earlier than %s", first.Host, first.release, target, purserImmutableInvoiceBoundary)
}

// rollbackBlocker is a replica that keeps its service from moving below a boundary. release is the release it runs
// with any RC suffix kept, or empty when its version cannot be read as a release.
type rollbackBlocker struct {
	runningInstance
	release string
}

// findRollbackBlockers returns, in detection order, the replicas of service that run boundary or newer, or a version
// that cannot be read, when target is older than boundary. Full versions are compared, so an RC boundary separates
// RCs of one release.
func findRollbackBlockers(instances []runningInstance, service, boundary, target string) []rollbackBlocker {
	if releases.CompareSemver(target, boundary) >= 0 {
		return nil
	}
	var blockers []rollbackBlocker
	for _, instance := range instances {
		if instance.Service != service {
			continue
		}
		release, ok := runningRelease(instance.Version)
		if !ok || releases.CompareSemver(release, boundary) >= 0 {
			blockers = append(blockers, rollbackBlocker{runningInstance: instance, release: release})
		}
	}
	return blockers
}

// rollbackBoundary is the first build of a service that older builds must not replace, and why.
type rollbackBoundary struct {
	service string
	version string
	reason  string
}

var rollbackBoundaries = []rollbackBoundary{
	{"commodore", "v0.3.17-rc2", "older builds do not apply tenant suspension"},
	{"foghorn", "v0.3.17-rc2", "older builds do not make the MistServer update check that waits for a compatible Helmsman"},
	{"quartermaster", "v0.3.17-rc2", "older builds do not make the cluster ownership checks on tenant-issued edge tokens"},
}

// serviceMove is a deploy name and the version a command is about to deploy for it.
type serviceMove struct {
	service string
	target  string
}

// releaseServiceMoves moves each manifest service to one release.
func releaseServiceMoves(manifest *inventory.Manifest, services []string, target string) []serviceMove {
	moves := make([]serviceMove, 0, len(services))
	for _, service := range services {
		moves = append(moves, serviceMove{service: releaseDeployName(manifest, service), target: target})
	}
	return moves
}

// provisionServiceMoves returns the version the provision render picks for each planned service task: the service's
// own version in the manifest, or the run's release when that is unset or names a channel.
func provisionServiceMoves(manifest *inventory.Manifest, plan *orchestrator.ExecutionPlan) []serviceMove {
	var moves []serviceMove
	for _, task := range plan.AllTasks {
		_, svc, ok := serviceConfigForTask(manifest.Services, task)
		if !ok {
			continue
		}
		config := provisioner.ServiceConfig{Version: svc.Version}
		applyPlatformReleaseVersionDefault(&config, manifest.ResolvedChannel())
		moves = append(moves, serviceMove{service: task.Type, target: config.Version})
	}
	return moves
}

// enforceRollbackBoundaries refuses moves that would replace a service at or above its rollback boundary with a build
// below it. It reads every manifest replica of the service, across cells and deploy aliases, and reads nothing when no
// move goes below a boundary. Commands call it on the version the operator asked for, before any change; restoring the
// previous build after a failed readiness check does not pass through here.
func enforceRollbackBoundaries(ctx context.Context, out io.Writer, sshPool *ssh.Pool, manifest *inventory.Manifest, moves []serviceMove) error {
	guarded := map[string]rollbackBoundary{}
	var below []serviceMove
	for _, boundary := range rollbackBoundaries {
		for _, move := range moves {
			move.target = releases.StripGitDescribeSuffix(move.target)
			if move.service != boundary.service || releases.CompareSemver(move.target, boundary.version) >= 0 || slices.Contains(below, move) {
				continue
			}
			guarded[move.service] = boundary
			below = append(below, move)
		}
	}
	if len(below) == 0 {
		return nil
	}

	view := *manifest
	view.Services = map[string]inventory.ServiceConfig{}
	view.Interfaces = nil
	for id, svc := range manifest.Services {
		if _, ok := guarded[releaseDeployName(manifest, id)]; ok {
			view.Services[id] = svc
		}
	}
	fmt.Fprintln(out, "[rollback check] reading the running version of each service that would move to an older build")
	instances, err := detectRunningVersionsFn(ctx, out, sshPool, &view)
	if interrupted := preflightInterrupted(ctx); interrupted != nil {
		return interrupted
	}
	if err != nil {
		return fmt.Errorf("[rollback check] read running service versions: %w", err)
	}
	return rollbackBoundaryRefusal(instances, below, guarded)
}

func rollbackBoundaryRefusal(instances []runningInstance, moves []serviceMove, boundaries map[string]rollbackBoundary) error {
	var problems []string
	for _, move := range moves {
		boundary := boundaries[move.service]
		for _, blocker := range findRollbackBlockers(instances, move.service, boundary.version, move.target) {
			running := "runs " + blocker.release
			if blocker.release == "" {
				running = fmt.Sprintf("reports version %q, which cannot be checked", blocker.Version)
			}
			problems = append(problems, fmt.Sprintf("%s on %s %s; moving %s to %s is not supported: %s; deploy a fixed release or %s or later instead",
				blocker.Service, blocker.Host, running, move.service, move.target, boundary.reason, boundary.version))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("[rollback check] refusing to deploy older builds:\n  - %s", strings.Join(problems, "\n  - "))
}

// runningRelease reads a detected version as a release: a `git describe` suffix is stripped, a missing leading v is
// added, and an RC suffix is kept. Empty, "dev", channel names, and digests are not releases.
func runningRelease(version string) (string, bool) {
	v := releases.StripGitDescribeSuffix(strings.TrimSpace(version))
	if v != "" && !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	if releases.ValidateVersion(v) != nil {
		return "", false
	}
	return v, true
}

// runningReleaseBase is runningRelease with a prerelease counted as its base release (v0.3.11-rc1 is v0.3.11).
func runningReleaseBase(version string) (string, bool) {
	release, ok := runningRelease(version)
	if !ok {
		return "", false
	}
	return releases.BaseVersion(release), true
}

// detectRunningVersions reads the release every platform-artifact replica in the manifest runs. Managed dependencies
// and host infrastructure are versioned independently and are skipped. A replica that is not installed contributes
// nothing; a detection error fails the whole read so the floor check fails closed.
func detectRunningVersions(ctx context.Context, out io.Writer, sshPool *ssh.Pool, manifest *inventory.Manifest) ([]runningInstance, error) {
	var ids []string
	for id, svc := range manifest.Services {
		if svc.Enabled {
			ids = append(ids, id)
		}
	}
	for id, svc := range manifest.Interfaces {
		if svc.Enabled {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var instances []runningInstance
	for _, id := range ids {
		deployName, err := classificationDeployName(manifest, id)
		if err != nil {
			return nil, fmt.Errorf("resolve deploy name for %s: %w", id, err)
		}
		if servicedefs.DeliveryClassFor(deployName) != servicedefs.DeliveryPlatformArtifact {
			continue
		}
		hosts, _ := resolveUpgradeHosts(manifest, id)
		for _, host := range hosts {
			fmt.Fprintf(out, "[source floor] detecting %s on %s\n", deployName, hostLabel(host))
			state, err := newServiceDetectorFn(sshPool, host).Detect(ctx, deployName)
			if err != nil {
				return nil, fmt.Errorf("detect %s on %s: %w", deployName, host.Name, err)
			}
			if state == nil || !state.Exists {
				continue
			}
			instances = append(instances, runningInstance{Service: deployName, Host: firstNonEmpty(host.Name, host.ExternalIP), Version: state.Version})
		}
	}
	return instances, nil
}
