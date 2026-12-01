package updater

import (
	"context"
	"fmt"
	"os"
)

type launchdController struct{}

func (launchdController) SignalMistUSR1(ctx context.Context) error {
	return signalMistWith(ctx,
		[]string{"launchctl", "kill", "USR1", "system/com.livepeer.frameworks.mistserver"},
		[]string{"launchctl", "kill", "USR1", fmt.Sprintf("gui/%d/com.livepeer.frameworks.mistserver", os.Getuid())},
		[]string{"pkill", "-USR1", "-o", "-x", "MistController"})
}

func (launchdController) RestartCaddy(ctx context.Context) error {
	return firstCommand(ctx,
		"launchctl", "kickstart", "-k", "system/com.livepeer.frameworks.caddy",
		"launchctl", "kickstart", "-k", fmt.Sprintf("gui/%d/com.livepeer.frameworks.caddy", os.Getuid()),
	)
}

func (launchdController) RestartMist(ctx context.Context) error {
	return firstCommand(ctx,
		"launchctl", "kickstart", "-k", "system/com.livepeer.frameworks.mistserver",
		"launchctl", "kickstart", "-k", fmt.Sprintf("gui/%d/com.livepeer.frameworks.mistserver", os.Getuid()),
	)
}
