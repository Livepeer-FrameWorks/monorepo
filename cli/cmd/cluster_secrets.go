package cmd

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"frameworks/cli/pkg/credentials"

	"github.com/spf13/cobra"
)

func newClusterSecretsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secrets",
		Short: "Generate cluster secret material for an operator-owned secret store",
	}
	cmd.AddCommand(newClusterSecretsGenerateSharedCmd())
	cmd.AddCommand(newClusterSecretsGenerateInternalCACmd())
	cmd.AddCommand(newClusterSecretsWriteInternalCABundleCmd())
	cmd.AddCommand(newClusterSecretsGenerateMediaAuthorityCmd())
	cmd.AddCommand(newClusterSecretsGenerateCapacityConsentCmd())
	cmd.AddCommand(newClusterSecretsGenerateNetworkObserverCmd())
	cmd.AddCommand(newClusterSecretsGenerateKafkaAuthCmd())
	cmd.AddCommand(newClusterSecretsRotateServiceTokenCmd())
	cmd.AddCommand(newClusterSecretsGenerateClickHouseAuthCmd())
	cmd.AddCommand(newClusterSecretsGenerateMetricsAuthCmd())
	return cmd
}

func newClusterSecretsGenerateClickHouseAuthCmd() *cobra.Command {
	var outputPath string
	cmd := &cobra.Command{
		Use:   "generate-clickhouse-auth",
		Short: "Generate the secret a replicated ClickHouse cluster's interserver and Keeper credentials derive from",
		Long:  "Writes CLICKHOUSE_CLUSTER_SECRET to a new mode-0600 dotenv fragment and refuses to overwrite an existing file. Import it into the SOPS-managed shared env. Provisioning derives the replicas' interserver password and the servers' Keeper identity from it; no service receives it. It never rotates other platform credentials.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(outputPath) == "" {
				return fmt.Errorf("--out is required")
			}
			values, err := credentials.GenerateClickHouseAuthMaterial()
			if err != nil {
				return err
			}
			if err := writeSecretFragment(outputPath, "ClickHouse cluster secret; merge with the existing shared-secret set.", values); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "ClickHouse cluster secret written to %s (mode 0600).\n", outputPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&outputPath, "out", "", "new dotenv fragment path (required; never overwritten)")
	return cmd
}

func newClusterSecretsGenerateKafkaAuthCmd() *cobra.Command {
	var outputPath string
	cmd := &cobra.Command{
		Use:   "generate-kafka-auth",
		Short: "Generate the root secret Kafka's SASL credentials derive from",
		Long:  "Writes KAFKA_SCRAM_ROOT_SECRET to a new mode-0600 dotenv fragment and refuses to overwrite an existing file. Import it into the SOPS-managed shared env. Provisioning derives each service principal's, the brokers' and the controllers' SASL password from it; services receive only their own password. It never rotates other platform credentials.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(outputPath) == "" {
				return fmt.Errorf("--out is required")
			}
			values, err := credentials.GenerateKafkaAuthMaterial()
			if err != nil {
				return err
			}
			if err := writeSecretFragment(outputPath, "Kafka SASL root secret; merge with the existing shared-secret set.", values); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Kafka SASL root secret written to %s (mode 0600).\n", outputPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&outputPath, "out", "", "new dotenv fragment path (required; never overwritten)")
	return cmd
}

func newClusterSecretsGenerateNetworkObserverCmd() *cobra.Command {
	var outputPath string
	cmd := &cobra.Command{
		Use:   "generate-network-observer",
		Short: "Generate the network observer's shared prober/Bridge secret",
		Long:  "Writes NETWORK_OBSERVER_SECRET to a new mode-0600 dotenv fragment and refuses to overwrite an existing file. Import it into the SOPS-managed shared env; provisioning renders it to the observer and Bridge, and the external probers use the same value. It never rotates other platform credentials.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(outputPath) == "" {
				return fmt.Errorf("--out is required")
			}
			values, err := credentials.GenerateNetworkObserverMaterial()
			if err != nil {
				return err
			}
			if err := writeSecretFragment(outputPath, "Network observer shared secret; merge with the existing shared-secret set.", values); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Network observer secret written to %s (mode 0600).\n", outputPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&outputPath, "out", "", "new dotenv fragment path (required; never overwritten)")
	return cmd
}

func newClusterSecretsGenerateInternalCACmd() *cobra.Command {
	var outputPath string
	cmd := &cobra.Command{
		Use:   "generate-internal-ca",
		Short: "Generate a managed internal service CA",
		Long:  "Writes a fresh root certificate plus its Navigator signing intermediate and private key to a new mode-0600 dotenv file. Import all three values into the operator-owned SOPS secret store, then securely remove the plaintext fragment.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(outputPath) == "" {
				return fmt.Errorf("--out is required")
			}
			values, err := credentials.GenerateInternalCADeploymentMaterial(time.Now())
			if err != nil {
				return err
			}
			if err := writeSecretFragment(outputPath, "Managed internal service CA; import all values together.", values); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Internal CA material written to %s (mode 0600).\n", outputPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&outputPath, "out", "", "new dotenv fragment path (required; never overwritten)")
	return cmd
}

func newClusterSecretsGenerateSharedCmd() *cobra.Command {
	var outputPath string
	cmd := &cobra.Command{
		Use:   "generate-shared",
		Short: "Generate a complete production shared-secret file",
		Long:  "Writes every shared platform secret required by production validation to a new mode-0600 dotenv file. Import it into the operator-owned SOPS secret store, then securely remove the plaintext fragment.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(outputPath) == "" {
				return fmt.Errorf("--out is required")
			}
			values, err := credentials.GenerateSharedDeploymentMaterial()
			if err != nil {
				return err
			}
			if err := writeSecretFragment(outputPath, "Complete production shared-secret set.", values); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Production shared secrets written to %s (mode 0600).\n", outputPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&outputPath, "out", "", "new dotenv fragment path (required; never overwritten)")
	return cmd
}

func newClusterSecretsGenerateMediaAuthorityCmd() *cobra.Command {
	var outputPath string
	cmd := &cobra.Command{
		Use:   "generate-media-authority",
		Short: "Generate media-authority signing, sealing, and state-encryption roots",
		Long:  "Writes a new dotenv fragment with mode 0600 and refuses to overwrite an existing file. Import all values into the production SOPS secret file, then securely remove the fragment.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(outputPath) == "" {
				return fmt.Errorf("--out is required")
			}
			values, err := credentials.GenerateMediaAuthorityDeploymentMaterial()
			if err != nil {
				return err
			}
			if err := writeSecretFragment(outputPath, "Media-authority upgrade values; merge with the existing shared-secret set.", values); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Media-authority deployment secrets written to %s (mode 0600).\n", outputPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&outputPath, "out", "", "new dotenv fragment path (required; never overwritten)")
	return cmd
}

func writeSecretFragment(outputPath, description string, values map[string]string) error {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var payload strings.Builder
	fmt.Fprintf(&payload, "# %s\n", description)
	payload.WriteString("# Import into the production SOPS-managed shared secret file.\n")
	for _, key := range keys {
		fmt.Fprintf(&payload, "%s=%s\n", key, values[key])
	}
	return writeExclusiveFile(outputPath, []byte(payload.String()), 0o600)
}

func newClusterSecretsGenerateCapacityConsentCmd() *cobra.Command {
	var outputPath string
	cmd := &cobra.Command{
		Use: "generate-capacity-consent", Short: "Generate a dedicated Quartermaster capacity-consent review signer",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(outputPath) == "" {
				return fmt.Errorf("--out is required")
			}
			values, err := credentials.GenerateCapacityConsentReviewMaterial()
			if err != nil {
				return err
			}
			if err := writeSecretFragment(outputPath, "Quartermaster capacity-consent review signer; import into the operator-owned secret store.", values); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Capacity consent review signer written to %s (mode 0600).\n", outputPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&outputPath, "out", "", "new dotenv fragment path (required; never overwritten)")
	return cmd
}

func newClusterSecretsGenerateMetricsAuthCmd() *cobra.Command {
	var outputPath string
	cmd := &cobra.Command{
		Use:   "generate-metrics-auth",
		Short: "Generate the VictoriaMetrics and Alertmanager basic-auth credentials",
		Long:  "Writes VICTORIAMETRICS_AUTH_PASSWORD, ALERTMANAGER_AUTH_PASSWORD and ALERTMANAGER_AUTH_PASSWORD_BCRYPT (the hash Alertmanager stores) to a new mode-0600 dotenv fragment and refuses to overwrite an existing file. Import all three into the SOPS-managed shared env. It never rotates other platform credentials.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(outputPath) == "" {
				return fmt.Errorf("--out is required")
			}
			values, err := credentials.GenerateMetricsAuthMaterial()
			if err != nil {
				return err
			}
			if err := writeSecretFragment(outputPath, "VictoriaMetrics and Alertmanager basic-auth credentials; merge with the existing shared-secret set.", values); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Metrics basic-auth credentials written to %s (mode 0600).\n", outputPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&outputPath, "out", "", "new dotenv fragment path (required; never overwritten)")
	return cmd
}
