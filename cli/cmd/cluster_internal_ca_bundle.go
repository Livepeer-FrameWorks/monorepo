package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"frameworks/cli/internal/internalpki"
	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/health"
	"frameworks/cli/pkg/inventory"
	fwssh "frameworks/cli/pkg/ssh"

	"github.com/spf13/cobra"
)

// defaultInternalCABundlePath is the bundle path suggested for a manifest
// that does not declare internal_ca_bundle yet.
const defaultInternalCABundlePath = "internal-ca.pem"

// hostInternalCABundlePath is where Privateer writes Navigator's CA bundle on
// every platform host.
const hostInternalCABundlePath = "/etc/frameworks/pki/ca.crt"

const hostInternalCABundleMissing = "__frameworks_ca_missing__"

func newClusterSecretsWriteInternalCABundleCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "write-internal-ca-bundle",
		Short: "Write the public internal CA bundle into the gitops checkout",
		Long: "Reads the internal CA root and intermediate certificates from the manifest's SOPS-managed shared env and writes them, " +
			"without the intermediate private key, to the manifest's internal_ca_bundle file (default " + defaultInternalCABundlePath +
			" next to cluster.yaml). Operator commands verify internal gRPC TLS against that file without decrypting the deployment secrets. " +
			"Commit the file; it holds only public certificates.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rc, err := resolveClusterManifest(cmd)
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			if !rc.SourcePersistsManifest {
				return fmt.Errorf("the manifest comes from a temporary GitHub checkout; run this against a local gitops checkout (--gitops-dir or --manifest) so the bundle can be committed")
			}
			sharedEnv, err := rc.SharedEnv()
			if err != nil {
				return err
			}
			manifestDir := filepath.Dir(rc.ManifestPath)
			bundle, err := internalpki.LoadCABundle(sharedEnv, manifestDir)
			if err != nil {
				return fmt.Errorf("read the internal CA certificates from the shared env: %w", err)
			}
			return writeInternalCABundle(cmd.OutOrStdout(), rc.Manifest, rc.ManifestPath, bundle)
		},
	}
}

// writeInternalCABundle writes bundle to the manifest's internal_ca_bundle
// file, or to the default path when the manifest declares none, and tells the
// operator what to commit.
func writeInternalCABundle(out io.Writer, manifest *inventory.Manifest, manifestPath, bundle string) error {
	declared := strings.TrimSpace(manifest.InternalCABundle)
	target := declared
	if target == "" {
		target = defaultInternalCABundlePath
	}
	path, changed, err := internalpki.WritePublicCABundle(target, filepath.Dir(manifestPath), bundle)
	if err != nil {
		return err
	}
	if changed {
		ux.Success(out, fmt.Sprintf("Internal CA bundle written to %s.", path))
	} else {
		fmt.Fprintf(out, "Internal CA bundle %s already holds the current certificates.\n", path)
	}
	if declared == "" {
		fmt.Fprintf(out, "Add `internal_ca_bundle: %s` to %s so operator commands use it.\n", target, manifestPath)
	}
	if changed || declared == "" {
		fmt.Fprintln(out, "Commit the bundle and the manifest to the gitops repository.")
	}
	return nil
}

// refreshInternalCABundle keeps the manifest's internal_ca_bundle file in
// step with the internal CA a provision run deployed. A GitHub-sourced
// manifest is a temporary checkout, so a stale bundle there is reported
// instead of written.
func refreshInternalCABundle(out io.Writer, manifest *inventory.Manifest, manifestPath string, persists bool, runtimeData map[string]any) error {
	declared := strings.TrimSpace(manifest.InternalCABundle)
	pki, ok := runtimeData["internal_pki_bootstrap"].(*internalPKIBootstrap)
	if declared == "" || !ok || pki == nil {
		return nil
	}
	if !persists {
		existing, err := os.ReadFile(filepath.Join(filepath.Dir(manifestPath), declared))
		if same, sameErr := internalpki.SameCABundle(existing, []byte(pki.CABundlePEM)); err != nil || sameErr != nil || !same {
			ux.Warn(out, fmt.Sprintf("The gitops repository's %s does not hold the deployed internal CA; run `frameworks cluster secrets write-internal-ca-bundle` in a local checkout and commit it.", declared))
		}
		return nil
	}
	return writeInternalCABundle(out, manifest, manifestPath, pki.CABundlePEM)
}

// doctorInternalCABundleChecks compares the manifest's public internal CA
// bundle with the bundle Privateer wrote on each platform host, so a bundle
// left behind by a CA rotation is found before operator commands refuse the
// services' certificates.
func doctorInternalCABundleChecks(pool *fwssh.Pool, manifest *inventory.Manifest, manifestDir string, targets []diagnoseHost) []doctorCheck {
	if !internalPKIBootstrapRequired(manifest) {
		return nil
	}
	declared := strings.TrimSpace(manifest.InternalCABundle)
	if declared == "" {
		result := &health.CheckResult{Name: "internal_ca_bundle", Status: yugabyteLayoutWarning, CheckedAt: time.Now(),
			Error: "the manifest declares no internal_ca_bundle; operator commands decrypt the shared env to read the internal CA"}
		return []doctorCheck{doctorStaticCheck("Internal CA bundle", doctorOutcome{result: result, passed: true, steps: []ux.NextStep{{
			Cmd: "frameworks cluster secrets write-internal-ca-bundle",
			Why: "Write the public CA bundle next to cluster.yaml, declare it as internal_ca_bundle, and commit both.",
		}}})}
	}
	bundle, readErr := internalpki.ReadPublicCABundle(declared, manifestDir)
	if readErr != nil {
		result := &health.CheckResult{Name: "internal_ca_bundle", Status: "unhealthy", Error: readErr.Error(), CheckedAt: time.Now()}
		return []doctorCheck{doctorStaticCheck("Internal CA bundle", doctorResultOutcome(result, internalCABundleRemediation()))}
	}
	checks := make([]doctorCheck, 0, len(targets))
	for _, target := range targets {
		if target.Edge {
			continue
		}
		host := target.Host
		checks = append(checks, doctorCheck{name: "Internal CA bundle on " + target.Name, run: func(ctx context.Context) doctorOutcome {
			return doctorResultOutcome(checkHostInternalCABundle(ctx, func() (fwssh.Runner, error) { return getRunner(host, pool) }, declared, bundle, hostInternalCABundlePath), internalCABundleRemediation())
		}})
	}
	return checks
}

func internalCABundleRemediation() ux.NextStep {
	return ux.NextStep{
		Cmd: "frameworks cluster secrets write-internal-ca-bundle",
		Why: "Rewrite the bundle from the internal CA in the shared env and commit it; if the host's bundle is the stale one, `frameworks cluster provision` redeploys the CA to Navigator and Privateer.",
	}
}

func hostInternalCABundleCommand(hostPath string) string {
	return fmt.Sprintf(`f='%s'; if [ -r "$f" ]; then cat "$f"; elif [ -e "$f" ]; then sudo -n cat "$f"; else echo %s; fi`, hostPath, hostInternalCABundleMissing)
}

// checkHostInternalCABundle compares bundle, the manifest's declared file,
// with the CA bundle at hostPath on one host.
func checkHostInternalCABundle(ctx context.Context, runner func() (fwssh.Runner, error), declared, bundle, hostPath string) *health.CheckResult {
	result := &health.CheckResult{Name: "internal_ca_bundle", CheckedAt: time.Now(), Metadata: map[string]string{"access": "ssh", "bundle": declared}}
	r, err := runner()
	if err != nil {
		result.Status, result.Error = "unhealthy", fmt.Sprintf("ssh connect: %v", err)
		return result
	}
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res, err := r.Run(probeCtx, hostInternalCABundleCommand(hostPath))
	if err != nil || res == nil || res.ExitCode != 0 {
		result.Status, result.Error = "unhealthy", "read "+hostPath+": "+diagnosticCommandError(res, err)
		return result
	}
	if strings.TrimSpace(res.Stdout) == hostInternalCABundleMissing {
		result.Status, result.Error = "unhealthy", hostPath+" is missing; Privateer has not written the internal CA on this host"
		return result
	}
	same, err := internalpki.SameCABundle([]byte(bundle), []byte(res.Stdout))
	if err != nil {
		result.Status, result.Error = "unhealthy", fmt.Sprintf("compare with %s: %v", hostPath, err)
		return result
	}
	if !same {
		result.Status, result.Error = "unhealthy", fmt.Sprintf("%s differs from the host's %s; operator commands would refuse this host's service certificates", declared, hostPath)
		return result
	}
	result.OK, result.Status = true, "healthy"
	result.Message = fmt.Sprintf("%s matches %s", declared, hostPath)
	return result
}
