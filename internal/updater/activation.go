package updater

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

func (application *Upgrader) runInstallStepOfTheNewRelease(ctx context.Context, executable, version string) error {
	command := exec.CommandContext(ctx, executable, "install", "--force", "--non-interactive")
	command.Env = append(os.Environ(), "UDM_IPTV_CONFIG="+application.ConfigPath, "UDM_IPTV_STATE_DIR="+application.StateDir)
	command.Stdout, command.Stderr = application.Out, application.Err
	command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
	if err := command.Run(); err != nil {
		return fmt.Errorf("install udm-iptv %s with its own install step: %w", version, err)
	}

	return nil
}
