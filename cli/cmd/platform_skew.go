package cmd

import (
	"errors"
	"fmt"
	"io"
	"strings"

	fwversion "github.com/Livepeer-FrameWorks/monorepo/pkg/version"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// platformSkewError reports a command the running platform release does not
// serve. Operators run one CLI against clusters on older releases during an
// upgrade, so an RPC or record kind added after the cluster's release is an
// expected answer, not a fault of the cluster.
type platformSkewError struct {
	Command  string // Command path the operator ran.
	Detail   string // What the platform refused, from its answer.
	Platform string // The cluster's release; empty when it could not be resolved.
	CLI      string
	Err      error
}

func (e *platformSkewError) Error() string {
	on := "this platform"
	if e.Platform != "" {
		on = "platform " + e.Platform
	}
	return fmt.Sprintf("%s is not available on %s (%s); this CLI is %s and the command needs a platform release that serves it", e.Command, on, e.Detail, e.CLI)
}

func (e *platformSkewError) Unwrap() error { return e.Err }

// platformSkewDetail reports whether err is a platform's refusal of something
// its release does not have: an RPC method it does not register, or a
// diagnostic access kind its Commodore does not know yet.
func platformSkewDetail(err error) (string, bool) {
	var skew *platformSkewError
	if errors.As(err, &skew) {
		return skew.Detail, true
	}
	st, ok := status.FromError(unwrapGRPCStatus(err))
	if !ok {
		return "", false
	}
	switch {
	case st.Code() == codes.Unimplemented:
		return st.Message(), true
	case st.Code() == codes.InvalidArgument && st.Message() == "unknown diagnostic kind":
		return "Commodore does not know this diagnostic access kind", true
	}
	return "", false
}

// unwrapGRPCStatus returns the error that carries the gRPC status itself.
// status.FromError on a wrapping error folds the wrapper's text into the
// message, which would hide the server's own words.
func unwrapGRPCStatus(err error) error {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if _, ok := e.(interface{ GRPCStatus() *status.Status }); ok {
			return e
		}
	}
	return err
}

// platformReleaseVersion resolves the cluster's release as doctor and
// migrations do: the manifest channel, through the GitOps release manifest.
var platformReleaseVersion = func(cmd *cobra.Command) (string, error) {
	out := cmd.OutOrStdout()
	cmd.SetOut(io.Discard)
	defer cmd.SetOut(out)
	rc, err := resolveClusterManifest(cmd)
	if err != nil {
		return "", err
	}
	if rc.Cleanup != nil {
		defer rc.Cleanup()
	}
	return resolveMigrationTarget(rc, "")
}

// ExplainPlatformSkew turns a command failure caused by the platform release
// not serving what this CLI asked for into a platformSkewError that names the
// platform release. Every other error is returned unchanged.
func ExplainPlatformSkew(cmd *cobra.Command, err error) error {
	detail, ok := platformSkewDetail(err)
	if !ok || cmd == nil {
		return err
	}
	var skew *platformSkewError
	if !errors.As(err, &skew) {
		skew = &platformSkewError{Command: cmd.CommandPath(), Detail: detail, Err: err}
	}
	if skew.CLI == "" {
		skew.CLI = fwversion.Version
	}
	if skew.Platform == "" {
		if v, verr := platformReleaseVersion(cmd); verr == nil {
			skew.Platform = v
		}
	}
	return skew
}

// skewSignalStatus labels a signal row whose source refused the request
// because its release predates it.
func skewSignalStatus(err error) (status, detail string, skewed bool) {
	d, ok := platformSkewDetail(err)
	if !ok {
		return "unknown", err.Error(), false
	}
	return "unavailable", "not served by this platform release: " + strings.TrimSpace(d), true
}
