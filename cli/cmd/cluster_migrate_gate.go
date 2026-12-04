package cmd

import (
	"context"
	"fmt"

	"frameworks/cli/internal/releases"
	"frameworks/cli/pkg/preflight"
	"frameworks/cli/pkg/ssh"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"

	"github.com/spf13/cobra"
)

// runPhaseDataMigrationGate refuses to apply SQL for phases whose safety
// depends on catalog-declared data migrations having completed first.
//
// Honest empty-state behavior:
//   - empty catalog → explicit "no required data migrations declared" line,
//     then proceeds.
//   - declared but unreportable → blocker, never silent pass.
func runPhaseDataMigrationGate(
	ctx context.Context,
	cmd *cobra.Command,
	rc *resolvedCluster,
	sshPool *ssh.Pool,
	phase string,
	targetVersion string,
	skip bool,
) error {
	if skip {
		fmt.Fprintf(cmd.OutOrStderr(), "[gate] WARNING: --skip-data-migration-check active; pre-%s gate bypassed.\n", phase)
		return nil
	}
	catalog, err := loadReleaseCatalog()
	if err != nil {
		return fmt.Errorf("[gate] embedded release catalog failed to load: %w; refusing to apply %s SQL (cannot verify required data migrations)", err, phase)
	}
	if len(catalog) == 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "[gate] release catalog is empty; no %s data migrations to check.\n", phase)
		return nil
	}
	reqs := preflight.CatalogRequirements(catalog, targetVersion)
	if len(reqs) == 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "[gate] no required data migrations declared up to %s.\n", targetVersion)
		return nil
	}
	// The states are read at once; one a release already read as completed is not read again.
	src := rememberCompletedDataMigrations(ctx, preflight.SSHStateSource(sshPool, manifestHostFor(rc.Manifest), manifestRuntimeFor(rc.Manifest)))
	src = readAheadDataMigrations(ctx, src, datamigrate.PrePhaseRequirements(reqs, phase, targetVersion, releases.CompareSemver, releases.BaseVersion))
	blockers, err := datamigrate.PrePhaseBlockers(ctx, src, reqs, phase, targetVersion, releases.CompareSemver, releases.BaseVersion)
	if err != nil {
		return fmt.Errorf("[gate] check %s data migrations: %w", phase, err)
	}
	blockers = withoutDryRunDataMigrations(blockers, rc)
	if len(blockers) > 0 {
		return dataMigrationRefusal(
			fmt.Sprintf("[gate] %s blocked: required data migrations not completed:", phase),
			fmt.Sprintf("[gate] %s blocked: the state of required data migrations could not be read:", phase),
			blockers)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "[gate] %d required data migration(s) checked for %s.\n", len(reqs), phase)
	return nil
}
