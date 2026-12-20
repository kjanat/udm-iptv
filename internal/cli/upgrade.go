package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/kjanat/udm-iptv/internal/updater"
)

func (application *Application) upgradeCommand() *cobra.Command {
	options := updater.UpgradeOptions{Repository: "kjanat/udm-iptv"}
	command := &cobra.Command{
		Use: "upgrade", Short: "Install the latest udm-iptv release", Args: cobra.NoArgs,
		Long: "Install updates. Preview builds automatically follow prereleases.",
		RunE: application.reportingUnless("upgrade", previewOnly, func(command *cobra.Command, _ []string) error {
			if !options.DryRun {
				if err := requireRoot(); err != nil {
					return err
				}
			}

			return application.upgrader().Upgrade(command.Context(), options)
		}),
	}
	flags := command.Flags()
	flags.StringVar(&options.Repository, "repository", options.Repository, "GitHub repository")
	flags.StringVar(&options.Version, "version", "latest", "release version or latest")
	flags.StringVar(&options.TokenFile, "token-file", "", "file containing a GitHub token for private repositories")
	flags.BoolVar(&options.Force, "force", false, "allow a reinstall, a downgrade or a major upgrade")
	flags.BoolVar(&options.Prerelease, "prerelease", false, "include prereleases when resolving latest")
	flags.BoolVar(&options.DryRun, "dry-run", false, "show what would be installed without changing anything")

	return command
}

func (application *Application) upgrader() *updater.Upgrader {
	upgrader := &updater.Upgrader{Version: application.Version, ConfigPath: application.ConfigPath, StateDir: application.StateDir, Out: application.Out, Err: application.Err}
	if inputIsInteractiveTerminal(application.In) {
		upgrader.ConfirmMajorVersionChange = application.confirmMajorVersionChange
	}

	return upgrader
}

func inputIsInteractiveTerminal(input io.Reader) bool {
	file, isFile := input.(*os.File)
	if !isFile {
		return false
	}
	connection, err := file.SyscallConn()
	if err != nil {
		return false
	}
	isTerminal := false
	if err := connection.Control(func(descriptor uintptr) {
		_, terminalSettingsError := unix.IoctlGetTermios(int(descriptor), unix.TCGETS)
		isTerminal = terminalSettingsError == nil
	}); err != nil {
		return false
	}

	return isTerminal
}

func (application *Application) confirmMajorVersionChange(_ context.Context, runningVersion, candidateVersion string) (bool, error) {
	question := "This upgrade moves udm-iptv from %s to %s, a major version change.\n" +
		"Remote reporting stays off until you answer the reporting question in `udm-iptv configure`, and a saved answer carries over.\n" +
		"Continue? [y/N] "
	if err := writef(application.Err, question, runningVersion, candidateVersion); err != nil {
		return false, err
	}
	answer, err := bufio.NewReader(application.In).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read the answer: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true, nil
	default:
		return false, nil
	}
}
