package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	goruntime "runtime"

	"frameworks/cli/internal/releases"
	"frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/provisioner"
	"github.com/spf13/cobra"
)

// newMoleculeArtifactsCmd prints, as KEY=VALUE lines for $GITHUB_ENV or env(1),
// the released artifacts a role's Molecule scenario reads from the
// environment. The release is the newest published one the embedded release
// catalog declares (provisioner.SelectMoleculeRelease). A variable already set
// in the environment is left out, so an explicit setting wins.
func newMoleculeArtifactsCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "molecule-artifacts <role>",
		Short:  "Print the released artifact variables a role's Molecule scenario reads",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			fetch := func(channel, version string) (*gitops.Manifest, error) {
				return gitops.FetchFromRepositoriesContext(cmd.Context(), gitops.FetchOptions{}, nil, channel, version)
			}
			return runMoleculeArtifacts(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), args[0], goruntime.GOARCH, fetch, os.LookupEnv)
		},
	}
}

func runMoleculeArtifacts(_ context.Context, w, status io.Writer, role, arch string, fetch func(channel, version string) (*gitops.Manifest, error), lookupEnv func(string) (string, bool)) error {
	if !provisioner.MoleculeHasArtifacts(role) {
		return nil
	}
	catalog, err := releases.CatalogOrError()
	if err != nil {
		return err
	}
	manifest, err := provisioner.SelectMoleculeRelease(fetch, catalog)
	if err != nil {
		return fmt.Errorf("molecule-artifacts: %w", err)
	}
	env, err := provisioner.MoleculeArtifactEnv(manifest, role, arch)
	if err != nil {
		return fmt.Errorf("molecule-artifacts: %w", err)
	}
	fmt.Fprintf(status, "molecule-artifacts: %s artifacts from release %s\n", role, manifest.PlatformVersion)
	for _, kv := range env {
		if value, set := lookupEnv(kv[0]); set && value != "" {
			fmt.Fprintf(status, "molecule-artifacts: %s is already set; keeping it\n", kv[0])
			continue
		}
		fmt.Fprintf(w, "%s=%s\n", kv[0], kv[1])
	}
	return nil
}
