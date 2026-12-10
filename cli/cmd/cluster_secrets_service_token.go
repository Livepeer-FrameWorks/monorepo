package cmd

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"frameworks/cli/pkg/credentials"

	"github.com/spf13/cobra"
)

func newClusterSecretsRotateServiceTokenCmd() *cobra.Command {
	var outputPath, stage string
	cmd := &cobra.Command{
		Use:   "rotate-service-token",
		Short: "Rotate SERVICE_TOKEN without rejecting any internal call",
		Long: `Computes one step of a SERVICE_TOKEN rotation from the manifest's shared env.
Run the steps in order, each followed by one rollout of every service
(cluster release apply, or cluster provision for the affected services):

  begin    writes SERVICE_TOKEN_ACCEPTED=<new> to --out; every replica then
           accepts both tokens and still sends the old one.
  promote  writes SERVICE_TOKEN=<new> and SERVICE_TOKEN_ACCEPTED=<old> to --out;
           every replica then sends the new token and still accepts the old one.
  finish   writes nothing; remove SERVICE_TOKEN_ACCEPTED from the shared env so
           only the new token is accepted.

The fragment is mode 0600 and never overwrites a file. Import its values with
gitops/scripts/sops-env.sh, then securely remove it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			step := credentials.ServiceTokenRotationStage(strings.TrimSpace(stage))
			if step == "" {
				return fmt.Errorf("--stage is required (begin, promote or finish)")
			}
			if step != credentials.ServiceTokenRotationFinish && strings.TrimSpace(outputPath) == "" {
				return fmt.Errorf("--out is required for --stage %s", step)
			}
			rc, err := resolveClusterManifest(cmd)
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			sharedEnv, err := rc.SharedEnv()
			if err != nil {
				return fmt.Errorf("load manifest env_files: %w", err)
			}
			return writeServiceTokenRotationStep(cmd.OutOrStdout(), step, sharedEnv, outputPath)
		},
	}
	cmd.Flags().StringVar(&stage, "stage", "", "rotation step: begin, promote or finish (required)")
	cmd.Flags().StringVar(&outputPath, "out", "", "new dotenv fragment path for begin and promote (never overwritten)")
	return cmd
}

// writeServiceTokenRotationStep plans stage against sharedEnv, writes the keys
// it sets to a new fragment, and tells the operator how to apply it and what
// to run next. Secret values never reach the output.
func writeServiceTokenRotationStep(out io.Writer, stage credentials.ServiceTokenRotationStage, sharedEnv map[string]string, outputPath string) error {
	step, err := credentials.PlanServiceTokenRotation(stage, sharedEnv)
	if err != nil {
		return err
	}
	if len(step.Set) > 0 {
		if err := writeSecretFragment(outputPath, fmt.Sprintf("SERVICE_TOKEN rotation, stage %s; set every key below in the shared env.", step.Stage), step.Set); err != nil {
			return err
		}
		fmt.Fprintf(out, "SERVICE_TOKEN rotation %s values written to %s (mode 0600).\n", step.Stage, outputPath)
		fmt.Fprintln(out, "Set each key of the fragment in the SOPS-managed shared env:")
		for _, key := range slices.Sorted(maps.Keys(step.Set)) {
			fmt.Fprintf(out, "  gitops/scripts/sops-env.sh set <shared-secrets-file> %s <value from the fragment>\n", key)
		}
	}
	for _, key := range step.Delete {
		fmt.Fprintln(out, "Remove the outgoing token from the SOPS-managed shared env:")
		fmt.Fprintf(out, "  gitops/scripts/sops-env.sh delete <shared-secrets-file> %s\n", key)
	}
	fmt.Fprintln(out, "Then roll every service so each replica loads the new env: frameworks cluster release apply --manifest <path> --version <current> --yes")
	switch step.Stage {
	case credentials.ServiceTokenRotationBegin:
		fmt.Fprintln(out, "Next: frameworks cluster secrets rotate-service-token --stage promote --out <new-file>")
	case credentials.ServiceTokenRotationPromote:
		fmt.Fprintln(out, "Update any saved CLI context that stores a service token (service_token in the frameworks config) to the new SERVICE_TOKEN.")
		fmt.Fprintln(out, "Next: frameworks cluster secrets rotate-service-token --stage finish")
	case credentials.ServiceTokenRotationFinish:
		fmt.Fprintln(out, "The rotation is complete once every service has rolled.")
	}
	return nil
}
