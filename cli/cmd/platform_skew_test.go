package cmd

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func stubPlatformRelease(t *testing.T, version string, err error) {
	t.Helper()
	previous := platformReleaseVersion
	platformReleaseVersion = func(*cobra.Command) (string, error) { return version, err }
	t.Cleanup(func() { platformReleaseVersion = previous })
}

func skewTestCommand() *cobra.Command {
	root := &cobra.Command{Use: "frameworks"}
	diagnose := &cobra.Command{Use: "diagnose"}
	outbox := &cobra.Command{Use: "outbox"}
	root.AddCommand(diagnose)
	diagnose.AddCommand(outbox)
	return outbox
}

// A v0.3.18 Foghorn answers an RPC added in v0.3.19 with Unimplemented; the
// operator is told the command is not available on that platform release.
func TestExplainPlatformSkewNamesPlatformRelease(t *testing.T) {
	stubPlatformRelease(t, "v0.3.18", nil)
	refusal := status.Error(codes.Unimplemented, "unknown method DiagnoseOperations for service foghorn.NodeControlService")
	err := ExplainPlatformSkew(skewTestCommand(), fmt.Errorf("no operational signals could be read: %w", refusal))
	var skew *platformSkewError
	if !errors.As(err, &skew) {
		t.Fatalf("err=%T %v, want *platformSkewError", err, err)
	}
	msg := err.Error()
	for _, want := range []string{"frameworks diagnose outbox is not available on platform v0.3.18", "unknown method DiagnoseOperations"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("the platform's refusal is no longer in the chain: %v", err)
	}
}

// Commodore of an older release refuses a diagnostic access kind it does not
// know; the access record must still precede the read, so the command stops,
// with the release named.
func TestExplainPlatformSkewCoversUnknownDiagnosticKind(t *testing.T) {
	stubPlatformRelease(t, "v0.3.18", nil)
	err := ExplainPlatformSkew(skewTestCommand(), diagnosticAccessError("x402", status.Error(codes.InvalidArgument, "unknown diagnostic kind")))
	if !strings.Contains(fmt.Sprint(err), "is not available on platform v0.3.18") {
		t.Fatalf("err=%v", err)
	}
}

func TestExplainPlatformSkewWithoutResolvableRelease(t *testing.T) {
	stubPlatformRelease(t, "", errors.New("no gitops source"))
	err := ExplainPlatformSkew(skewTestCommand(), status.Error(codes.Unimplemented, "unknown method X"))
	if !strings.Contains(fmt.Sprint(err), "is not available on this platform (unknown method X)") {
		t.Fatalf("err=%v", err)
	}
}

func TestExplainPlatformSkewLeavesOtherErrorsAlone(t *testing.T) {
	stubPlatformRelease(t, "v0.3.18", nil)
	for _, in := range []error{
		errors.New("boom"),
		status.Error(codes.Unavailable, "connection refused"),
		status.Error(codes.InvalidArgument, "tenant_id must be a UUID"),
	} {
		var skew *platformSkewError
		if got := ExplainPlatformSkew(skewTestCommand(), in); errors.As(got, &skew) || got.Error() != in.Error() {
			t.Errorf("ExplainPlatformSkew(%v) = %v, want unchanged", in, got)
		}
	}
}

func TestSkewSignalStatusMarksUnservedRPCUnavailable(t *testing.T) {
	state, detail, skewed := skewSignalStatus(status.Error(codes.Unimplemented, "unknown method DiagnoseOperations"))
	if !skewed || state != "unavailable" || !strings.Contains(detail, "not served by this platform release") {
		t.Fatalf("state=%q detail=%q skewed=%t", state, detail, skewed)
	}
	state, _, skewed = skewSignalStatus(errors.New("dial tcp: timeout"))
	if skewed || state != "unknown" {
		t.Fatalf("a connection failure was labelled %q", state)
	}
}
