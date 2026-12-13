package cmd

import (
	"errors"
	"fmt"
	"os"

	"frameworks/cli/pkg/provisioner"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
)

// edgeHostBaselineFlags are the host baseline flags of the commands that
// install an edge (`edge provision`, `edge deploy`, `cluster nodes add`).
type edgeHostBaselineFlags struct {
	mode               string
	keepLocalDiscovery bool
	yes                bool
	// tune is the deprecated --tune: --tune=false keeps the host baseline
	// advise-only, like --host-baseline=check.
	tune bool
}

func (f *edgeHostBaselineFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.mode, "host-baseline", provisioner.HostBaselineApply, "Host baseline (node_tuning sysctls, limits, resolver policy): apply, after the plan is confirmed on a self-hosted host, or check to leave the host unchanged and only report it")
	cmd.Flags().BoolVar(&f.keepLocalDiscovery, "keep-local-discovery", false, "Keep systemd-resolved's LLMNR and mDNS listeners")
	cmd.Flags().BoolVarP(&f.yes, "yes", "y", false, "Apply the host baseline plan without asking for confirmation")
	cmd.Flags().BoolVar(&f.tune, "tune", true, "Deprecated: the host baseline applies on every provision; --tune=false is --host-baseline=check")
	mustMarkDeprecatedFlag(cmd, "tune", "the host baseline applies on every provision; use --host-baseline=check to leave the host unchanged")
}

// configure sets the host baseline fields of an edge provision for policy.
func (f *edgeHostBaselineFlags) configure(cmd *cobra.Command, cfg *provisioner.EdgeProvisionConfig, policy string) error {
	mode, err := provisioner.NormalizeHostBaseline(f.mode)
	if err != nil {
		return err
	}
	if cmd.Flags().Changed("tune") && !f.tune && !cmd.Flags().Changed("host-baseline") {
		mode = provisioner.HostBaselineCheck
	}
	cfg.HostPolicy = policy
	cfg.HostBaseline = mode
	cfg.KeepLocalDiscovery = f.keepLocalDiscovery
	cfg.ConfirmHostBaseline = confirmHostBaseline(f.yes)
	return nil
}

// confirmHostBaseline asks the operator to confirm a self-hosted host's
// baseline plan, which the provisioner has just printed. --yes accepts it; a
// session without a terminal must pass --yes or --host-baseline=check.
func confirmHostBaseline(yes bool) func(provisioner.HostBaselinePlan) error {
	if yes {
		return nil
	}
	return func(provisioner.HostBaselinePlan) error {
		if !isatty.IsTerminal(os.Stdin.Fd()) {
			return errors.New("the host baseline plan above needs confirmation: re-run with --yes to apply it, or --host-baseline=check to leave the host unchanged")
		}
		if !promptConfirm("Apply this host baseline?", false) {
			return fmt.Errorf("host baseline not confirmed; nothing was changed (re-run with --host-baseline=check to provision without it)")
		}
		return nil
	}
}
