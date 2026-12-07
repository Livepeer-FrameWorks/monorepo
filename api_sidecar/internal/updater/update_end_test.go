package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// endsAfterCheck is the context of an update that ends right after it was
// first asked whether it still runs.
type endsAfterCheck struct {
	context.Context
	end context.CancelFunc
}

func (c endsAfterCheck) Err() error {
	err := c.Context.Err()
	c.end()
	return err
}

// updateThatEnds returns the context of an update that ends right before or
// right after the check that precedes its first change.
func updateThatEnds(t *testing.T, afterCheck bool) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	if afterCheck {
		return endsAfterCheck{Context: ctx, end: cancel}
	}
	cancel()
	return ctx
}

// stepRecordingController records the context of each service step.
type stepRecordingController struct {
	fakeServiceController
	steps  int
	err    error
	bounds int
}

func (c *stepRecordingController) record(ctx context.Context) error {
	c.steps++
	c.err = ctx.Err()
	if _, bounded := ctx.Deadline(); bounded {
		c.bounds++
	}
	return c.err
}

func (c *stepRecordingController) RestartCaddy(ctx context.Context) error   { return c.record(ctx) }
func (c *stepRecordingController) SignalMistUSR1(ctx context.Context) error { return c.record(ctx) }

func writeProgram(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// An update that ends before its first change to installed files leaves them
// alone. One that ends right after that check finishes the component.
func TestUpdateEndsOnlyBeforeTheFirstChange(t *testing.T) {
	// Each install returns the program it replaces and how many service steps
	// it needs.
	installs := map[string]struct {
		install func(t *testing.T, ctx context.Context, artifact, folder string) error
		program string
		steps   int
	}{
		"helmsman": {program: "helmsman", install: func(t *testing.T, ctx context.Context, artifact, folder string) error {
			t.Helper()
			t.Cleanup(SetHelmsmanExecutableForTest(filepath.Join(folder, "helmsman")))
			restart, err := applyHelmsman(ctx, artifact, &ipcpb.DesiredComponent{Component: "helmsman", Version: "v1"})
			if restart != (err == nil) {
				t.Errorf("restart asked for: %t with error %v", restart, err)
			}
			return err
		}},
		"caddy": {program: "caddy", steps: 1, install: func(_ *testing.T, ctx context.Context, artifact, folder string) error {
			return applyCaddy(ctx, artifact, folder, &ipcpb.DesiredComponent{Component: "caddy", Version: "v1"})
		}},
		"mist": {program: "root/bin/MistController", steps: 1, install: func(t *testing.T, ctx context.Context, _, folder string) error {
			t.Helper()
			staged := filepath.Join(folder, "staged")
			writeProgram(t, filepath.Join(staged, "bin", "MistController"), "new")
			return replaceMistPayloadInPlace(ctx, staged, filepath.Join(folder, "root"), func() error {
				// The update has ended once its files are in place, also without the check.
				_ = ctx.Err()
				unclear, err := signalMistReload(ctx)
				return errors.Join(unclear, err)
			})
		}},
	}
	for name, component := range installs {
		for _, afterCheck := range []bool{false, true} {
			title, want, wantSteps := name+" before the check", "old", 0
			if afterCheck {
				title, want, wantSteps = name+" after the check", "new", component.steps
			}
			t.Run(title, func(t *testing.T) {
				controller := &stepRecordingController{}
				t.Cleanup(SetServiceControllerForTest(controller))
				folder, artifact := t.TempDir(), filepath.Join(t.TempDir(), "artifact")
				writeProgram(t, artifact, "new")
				program := filepath.Join(folder, component.program)
				writeProgram(t, program, "old")
				before, err := os.Stat(program)
				if err != nil {
					t.Fatal(err)
				}

				ctx := updateThatEnds(t, afterCheck)
				installErr := component.install(t, ctx, artifact, folder)
				if ctx.Err() == nil {
					t.Error("the update did not end")
				}
				if afterCheck && installErr != nil {
					t.Errorf("error %v, want the component finished", installErr)
				}
				if !afterCheck && !errors.Is(installErr, context.Canceled) {
					t.Errorf("error %v, want the end of the update", installErr)
				}
				if installed, readErr := os.ReadFile(program); readErr != nil || string(installed) != want {
					t.Errorf("installed %q, %v, want %q", installed, readErr, want)
				}
				if after, statErr := os.Stat(program); !afterCheck && (statErr != nil || !os.SameFile(before, after)) {
					t.Errorf("the installed file was replaced and put back: %v", statErr)
				}
				if controller.steps != wantSteps || controller.err != nil || controller.bounds != wantSteps {
					t.Errorf("%d service steps, %d with a limit, context error %v; want %d, all with a limit and no error",
						controller.steps, controller.bounds, controller.err, wantSteps)
				}
				if leftovers, globErr := filepath.Glob(filepath.Join(folder, ".mistserver-*")); globErr != nil || len(leftovers) != 0 {
					t.Errorf("left %v, %v", leftovers, globErr)
				}
			})
		}
	}
}

func TestVersionOnlyUpdateEndsOnlyBeforeItsChange(t *testing.T) {
	for name, afterCheck := range map[string]bool{"before the check": false, "after the check": true} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			if componentVersionPath() != filepath.Join(home, ".config/frameworks/component-versions.env") {
				t.Skip("machine has production component-version dirs; refusing to write there")
			}
			result := Apply(updateThatEnds(t, afterCheck), &ipcpb.DesiredComponent{Component: "config_schema", Version: "v9"})
			if result.Success != afterCheck {
				t.Errorf("result %+v, want success %t", result, afterCheck)
			}
			if recorded := len(ReadComponentVersions()) != 0; recorded != afterCheck {
				t.Errorf("version recorded: %t, want %t", recorded, afterCheck)
			}
		})
	}
}

// An unanswered login check does not stop an update, but the end of the update
// does.
func TestMistUpdateThatEndedBeforeItsLoginCheckFails(t *testing.T) {
	appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result := Apply(ctx, &ipcpb.DesiredComponent{
		Component: "mist", Version: "v1", ArtifactUrl: "http://127.0.0.1:1/mist", Checksum: "sha256:00",
	})
	if result.Success || !strings.Contains(result.Detail, context.Canceled.Error()) {
		t.Errorf("result %+v, want a failure with its reason", result)
	}
}
