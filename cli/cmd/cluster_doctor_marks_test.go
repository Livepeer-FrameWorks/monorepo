package cmd

import (
	"bytes"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"frameworks/cli/internal/readiness"
	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/health"
	"frameworks/cli/pkg/inventory"
	"github.com/spf13/cobra"
)

// A check that counts as failed, and so fails the command, carries [FAIL];
// [WARN] is for what passes.
func TestDoctorMarksEveryFailedCheckAsFailed(t *testing.T) {
	for status, want := range map[string]string{
		"degraded":            "[FAIL]",
		"unhealthy":           "[FAIL]",
		"":                    "[FAIL]",
		yugabyteLayoutWarning: "[WARN]",
	} {
		result := &health.CheckResult{Status: status, Error: "reason"}
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		printHealthResult(cmd, "fixture", result)
		if !strings.HasPrefix(out.String(), want) {
			t.Errorf("status %q printed %q, want %s", status, out.String(), want)
		}
		if passed := doctorInfraOutcome("fixture", result).passed(); passed != (want == "[WARN]") {
			t.Errorf("status %q passed = %v beside its mark %s", status, passed, want)
		}
	}
}

func TestDoctorControlPlaneMarksAgreeWithTheExitStatus(t *testing.T) {
	failLine := regexp.MustCompile(`(?m)^\[FAIL\]`)
	for name, tc := range map[string]struct {
		report   readiness.Report
		wantFail bool
	}{
		"problem":      {readiness.Report{Checked: true, Warnings: []readiness.Warning{{Subject: "x", Detail: "no default cluster"}}}, true},
		"healthy":      {readiness.Report{Checked: true}, false},
		"not verified": {readiness.Report{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&out)
			cmd.SetContext(t.Context())
			rc := &resolvedCluster{Manifest: &inventory.Manifest{}, ManifestPath: filepath.Join(t.TempDir(), "cluster.yaml")}
			err := runDoctorWithControlPlane(cmd, rc, false, func(cmd *cobra.Command, _ *resolvedCluster, _ string, _ map[string]string, _ bool) (readiness.Report, []ux.NextStep) {
				return renderDoctorControlPlane(cmd, "tenant", "", tc.report)
			})
			if (err != nil) != tc.wantFail {
				t.Fatalf("exit error %v, want failure %v:\n%s", err, tc.wantFail, out.String())
			}
			if failLine.MatchString(out.String()) != tc.wantFail {
				t.Errorf("a line that starts with [FAIL], want %v:\n%s", tc.wantFail, out.String())
			}
			if strings.Contains(out.String(), "[FAIL]") != tc.wantFail {
				t.Errorf("summary marks a failure, want %v:\n%s", tc.wantFail, out.String())
			}
		})
	}
}
