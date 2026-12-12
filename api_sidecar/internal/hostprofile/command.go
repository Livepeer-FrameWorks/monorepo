package hostprofile

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"time"
)

// RunCommand runs `helmsman host-profile <subcommand>`. `apply` is what the
// frameworks-host-profile unit runs as root:
//
//	helmsman host-profile apply --spool <file> --status <file>
//
// It exits non-zero only when the status file cannot be written; a refused
// or failed profile is a result the status file carries.
func RunCommand(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "apply" {
		return errors.New("usage: helmsman host-profile apply --spool <file> --status <file>")
	}
	fs := flag.NewFlagSet("host-profile apply", flag.ContinueOnError)
	fs.SetOutput(stderr)
	spool := fs.String("spool", "", "spool file Helmsman writes")
	status := fs.String("status", DefaultStatusPath, "status file Helmsman reads")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *spool == "" {
		return errors.New("--spool is required")
	}
	if runtime.GOOS != "linux" {
		return fmt.Errorf("the host profile helper runs on Linux only, not %s", runtime.GOOS)
	}
	if os.Geteuid() != 0 {
		return errors.New("the host profile helper must run as root")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	result, err := Apply(ctx, SystemHost(), *spool, *status)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "host profile: result=%s applied_revision=%d attempted_revision=%d reason=%s detail=%s\n",
		result.Result, result.AppliedRevision, result.AttemptedRevision, result.Reason, result.Detail)
	return nil
}
