//go:build !linux

package updater

import "context"

// mistReloadShowsProgram: see procctl_mist_reload_linux.go.
var mistReloadShowsProgram = false

// Linux production edges verify the controller's executable through /proc.
// launchd has no equivalent stable, unprivileged process-executable interface;
// its completion is covered by the existing fresh-heartbeat warmup probe.
func waitMistControllerReload(context.Context, string) error { return nil }

// controllerRunsFile cannot see which file runs here, so it never says yes.
func controllerRunsFile(string) bool { return false }
