package installer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	systemd "github.com/coreos/go-systemd/v22/dbus"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/filemode"
	"github.com/kjanat/udm-iptv/internal/proxycheck"
	"github.com/kjanat/udm-iptv/internal/runtimebundle"
	"github.com/kjanat/udm-iptv/internal/service"
)

// SystemBackend applies plans using the host filesystem and systemd.
// Callbacks connect completion generation, health checks and reporting.
type SystemBackend struct {
	Out, Err       io.Writer
	Completion     func(context.Context) ([]byte, error)
	Health         func(context.Context) error
	Failure        func(context.Context, error) error
	Saved, Healthy func(config.Config)
}

var (
	errAlreadyInstalled     = errors.New("udm-iptv is already installed; use --force to replace it")
	errActiveStateIsNotText = errors.New("systemd reported an ActiveState that is not text")
)

const (
	unitPath       = "/etc/systemd/system/udm-iptv.service"
	tmpfilesPath   = "/etc/tmpfiles.d/udm-iptv.conf"
	commandPath    = "/usr/local/bin/udm-iptv"
	completionPath = "/etc/bash_completion.d/udm-iptv"

	serviceEnablementLinkPath      = "/etc/systemd/system/multi-user.target.wants/udm-iptv.service"
	legacyPackageConfigurationPath = "/etc/udm-iptv.conf"
	legacyConfigurationBackupName  = "legacy.conf"
	obsoleteRestoreUnitName        = "udm-iptv-restore.service"
	obsoleteRestoreUnitPath        = "/etc/systemd/system/udm-iptv-restore.service"
	goPackageMarkerPath            = "/usr/share/udm-iptv/go-package"
	legacyDaemonPath               = "/usr/lib/udm-iptv/udm-iptvd"
)

type obsoleteUnitControl struct {
	activeState func(context.Context, string) (string, error)
	stop        func(context.Context, string) error
	resetFailed func(context.Context, string) error
	reload      func(context.Context) error
	disconnect  func()
}

// PreserveProxy snapshots program and its ELF dependencies for offline recovery.
func PreserveProxy(stateDir, program string) error {
	source, err := exec.LookPath(program)
	if err != nil {
		_, _, cachedErr := runtimebundle.Command(stateDir, program, nil)
		if cachedErr != nil {
			return fmt.Errorf("find %s in PATH or the offline runtime: %w", program, errors.Join(err, cachedErr))
		}
		return nil
	}
	if err := runtimebundle.Preserve(stateDir, program, source); err != nil {
		return fmt.Errorf("preserve %s for firmware recovery: %w", program, err)
	}
	return nil
}

func installedExecutable(plan Plan) string {
	return filepath.Join(plan.StateDir, "bin", "udm-iptv")
}

// Preflight checks ownership and proxy conflicts before installation mutations.
func (backend SystemBackend) Preflight(ctx context.Context, plan Plan) error {
	if Installed(plan.StateDir) && !plan.Replace && !sameFile(plan.Executable, installedExecutable(plan)) {
		return errAlreadyInstalled
	}

	if err := proxycheck.Check(ctx); err != nil {
		return fmt.Errorf("check multicast proxy before installation: %w", err)
	}
	if _, err := inspectLegacyNetwork(plan, systemLegacyNetworkLinks()); err != nil {
		return err
	}
	return nil
}

// PreserveRuntime snapshots the proxy and its libraries for offline recovery.
func (backend SystemBackend) PreserveRuntime(_ context.Context, plan Plan) error {
	return PreserveProxy(plan.StateDir, plan.Config.Proxy.Program)
}

// SaveConfig writes the planned configuration and reports it as saved. It
// refuses when the file differs from the one the install loaded.
func (backend SystemBackend) SaveConfig(_ context.Context, plan Plan) error {
	if _, err := config.RefuseToReplaceAConfigurationFileChangedSince(plan.ConfigPath, plan.ConfigurationFileBeforeInstallLoadedIt); err != nil {
		return fmt.Errorf("save configuration to %s: %w", plan.ConfigPath, err)
	}
	if err := config.Save(plan.ConfigPath, plan.Config); err != nil {
		return fmt.Errorf("save configuration to %s: %w", plan.ConfigPath, err)
	}
	if backend.Saved != nil {
		backend.Saved(plan.Config)
	}

	return nil
}

// RemoveLegacy removes the legacy Debian package once its config is imported.
func (backend SystemBackend) RemoveLegacy(ctx context.Context, plan Plan) error {
	return removeLegacyPackage(ctx, plan, backend.Out, backend.Err)
}

// CopyBinary installs the running executable into the state directory.
func (backend SystemBackend) CopyBinary(_ context.Context, plan Plan) error {
	target := installedExecutable(plan)
	if err := atomicfile.Copy(plan.Executable, target); err != nil {
		return fmt.Errorf("install executable at %s: %w", target, err)
	}

	return nil
}

// WriteFiles writes the unit, links, tmpfiles rule and shell completion.
func (backend SystemBackend) WriteFiles(ctx context.Context, plan Plan) error {
	return backend.writeFiles(ctx, installedExecutable(plan), plan)
}

// Activate reloads systemd, enables the unit and restarts the service.
func (backend SystemBackend) Activate(ctx context.Context, plan Plan) error {
	if err := migrateLegacyNetwork(plan, systemLegacyNetworkLinks()); err != nil {
		return err
	}
	err := activateService(ctx)
	if err != nil && backend.Failure != nil {
		// Capture the failed unit before the installation transaction rolls back.
		return backend.Failure(ctx, err)
	}
	return err
}

// CheckHealth waits for readiness, which commits the installation, and
// reports the configuration as applied.
func (backend SystemBackend) CheckHealth(ctx context.Context, plan Plan) error {
	err := backend.Health(ctx)
	if err != nil {
		return fmt.Errorf("installation completed but the service is unhealthy: %w", err)
	}
	if backend.Healthy != nil {
		backend.Healthy(plan.Config)
	}
	return nil
}

// Cleanup removes obsolete legacy recovery files.
func (backend SystemBackend) Cleanup(ctx context.Context, plan Plan) error {
	if err := retireObsoleteRestoreUnit(ctx, obsoleteRestoreUnitPath, connectObsoleteUnitControl); err != nil {
		return err
	}
	if err := removeObsoleteLegacyFiles(plan.StateDir); err != nil {
		return err
	}
	backup := filepath.Join(plan.StateDir, legacyConfigurationBackupName)
	return moveLegacyPackageConfigurationToBackup(legacyPackageConfigurationPath, backup)
}

func connectObsoleteUnitControl(ctx context.Context) (obsoleteUnitControl, error) {
	connection, err := systemd.NewSystemConnectionContext(ctx)
	if err != nil {
		return obsoleteUnitControl{}, fmt.Errorf("connect to systemd: %w", err)
	}

	return obsoleteUnitControl{
		activeState: func(ctx context.Context, unit string) (string, error) {
			property, err := connection.GetUnitPropertyContext(ctx, unit, "ActiveState")
			if err != nil {
				return "", fmt.Errorf("read ActiveState: %w", err)
			}
			state, ok := property.Value.Value().(string)
			if !ok {
				return "", errActiveStateIsNotText
			}

			return state, nil
		},
		stop:        func(ctx context.Context, unit string) error { return service.Stop(ctx, connection, unit) },
		resetFailed: connection.ResetFailedUnitContext,
		reload:      connection.ReloadContext,
		disconnect:  connection.Close,
	}, nil
}

// systemd keeps a unit whose file is deleted loaded until the unit is
// inactive and systemd reloads.
func retireObsoleteRestoreUnit(ctx context.Context, unitFile string, connect func(context.Context) (obsoleteUnitControl, error)) error {
	if _, err := os.Lstat(unitFile); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("inspect obsolete unit file %s: %w", unitFile, err)
	}
	control, err := connect(ctx)
	if err != nil {
		return fmt.Errorf("retire obsolete unit file %s: %w", unitFile, err)
	}
	defer control.disconnect()
	if err := quiesceObsoleteRestoreUnit(ctx, control); err != nil {
		return err
	}
	if err := os.Remove(unitFile); err != nil {
		return fmt.Errorf("remove obsolete unit file %s: %w", unitFile, err)
	}
	if err := control.reload(ctx); err != nil {
		return fmt.Errorf("reload systemd after removing %s: %w", obsoleteRestoreUnitName, err)
	}

	return nil
}

func quiesceObsoleteRestoreUnit(ctx context.Context, control obsoleteUnitControl) error {
	state, err := control.activeState(ctx, obsoleteRestoreUnitName)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", obsoleteRestoreUnitName, err)
	}
	switch state {
	case "inactive":
	case "failed":
		if err := control.resetFailed(ctx, obsoleteRestoreUnitName); err != nil {
			return fmt.Errorf("reset failed %s: %w", obsoleteRestoreUnitName, err)
		}
	default:
		if err := control.stop(ctx, obsoleteRestoreUnitName); err != nil {
			return fmt.Errorf("retire the obsolete restore unit: %w", err)
		}
	}

	return nil
}

func moveLegacyPackageConfigurationToBackup(packageConfigurationPath, backupPath string) error {
	data, err := os.ReadFile(packageConfigurationPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read legacy configuration %s: %w", packageConfigurationPath, err)
	}
	if err := atomicfile.Write(backupPath, data, filemode.PrivateFile); err != nil {
		return fmt.Errorf("back up legacy configuration to %s: %w", backupPath, err)
	}
	if err := os.Remove(packageConfigurationPath); err != nil {
		return fmt.Errorf("remove legacy configuration %s: %w", packageConfigurationPath, err)
	}

	return nil
}

func removeObsoleteLegacyFiles(stateDir string) error {
	for _, obsolete := range []string{
		obsoleteRestoreUnitPath,
		"/etc/systemd/system/multi-user.target.wants/udm-iptv-restore.service",
		filepath.Join(stateDir, "udm-iptv-restore"),
		filepath.Join(stateDir, "udm-iptv.deb"),
		filepath.Join(stateDir, "debconf.preseed"),
		filepath.Join(stateDir, "udm-iptv.conf"),
		filepath.Join(stateDir, legacyNetworkPending),
	} {
		err := os.Remove(obsolete)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove obsolete installation file %s: %w", obsolete, err)
		}
	}

	return nil
}

func removeLegacyPackage(ctx context.Context, plan Plan, output, errorOutput io.Writer) error {
	if _, err := os.Stat(goPackageMarkerPath); err == nil {
		return nil
	}
	query := exec.CommandContext(ctx, "dpkg-query", "-W", "-f=${db:Status-Status}", "udm-iptv")
	status, err := query.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return nil // dpkg-query reports an unknown package with exit code 1.
		}

		return fmt.Errorf("inspect legacy package: %w", err)
	}
	if strings.TrimSpace(string(status)) != "installed" {
		return nil
	}
	if err := saveV4NetworkHandover(plan, legacyPackageConfigurationPath, systemLegacyNetworkLinks()); err != nil {
		return err
	}
	if err := writeString(output, "Removing the legacy Debian package after importing its configuration...\n"); err != nil {
		return err
	}
	remove := exec.CommandContext(ctx, "dpkg", "--remove", "udm-iptv")
	remove.Stdout, remove.Stderr = output, errorOutput
	if err := remove.Run(); err != nil {
		return fmt.Errorf("remove legacy package: %w", err)
	}

	return nil
}

func systemdUnit(target, configPath, stateDir string) string {
	return fmt.Sprintf(`[Unit]
Description=Routed IPTV for UniFi OS
After=network-online.target
Wants=network-online.target
Conflicts=igmpproxy.service

[Service]
Type=notify
NotifyAccess=main
Environment=%s
ExecStart=%s daemon --config %s
Restart=on-failure
RestartSec=5s
TimeoutStartSec=45s
TimeoutStopSec=30s
KillMode=mixed

[Install]
WantedBy=multi-user.target
`, systemdQuote("UDM_IPTV_STATE_DIR="+stateDir), systemdQuote(target), systemdQuote(configPath))
}

func systemdQuote(value string) string {
	value = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`).Replace(value)

	return `"` + value + `"`
}

func replaceSymlink(target, path string) error {
	if current, err := os.Readlink(path); err == nil && current == target {
		return nil
	}
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale link %s: %w", path, err)
	}
	err = os.MkdirAll(filepath.Dir(path), filemode.SharedDir)
	if err != nil {
		return fmt.Errorf("create parent directory for %s: %w", path, err)
	}
	if err := os.Symlink(target, path); err != nil {
		return fmt.Errorf("link %s to %s: %w", path, target, err)
	}

	return nil
}

func sameFile(left, right string) bool {
	a, errA := os.Stat(left)
	b, errB := os.Stat(right)

	return errA == nil && errB == nil && os.SameFile(a, b)
}

// Installed reports whether the persistent executable under stateDir and its
// systemd unit both exist. dpkg unpacks the executable before postinst
// installs the unit.
func Installed(stateDir string) bool {
	return regularFile(filepath.Join(stateDir, "bin", "udm-iptv")) && regularFile(unitPath)
}

func regularFile(path string) bool {
	info, err := os.Stat(path)

	return err == nil && info.Mode().IsRegular()
}

func (backend SystemBackend) writeFiles(ctx context.Context, target string, plan Plan) error {
	unit := systemdUnit(target, plan.ConfigPath, plan.StateDir)
	if err := atomicfile.Write(unitPath, []byte(unit), filemode.SharedFile); err != nil {
		return fmt.Errorf("write systemd unit: %w", err)
	}
	tmpfiles := fmt.Sprintf("L+ %s - - - - %s\n", commandPath, target)
	if err := atomicfile.Write(tmpfilesPath, []byte(tmpfiles), filemode.SharedFile); err != nil {
		return fmt.Errorf("write tmpfiles rule: %w", err)
	}
	if err := replaceSymlink(target, commandPath); err != nil {
		return err
	}
	if err := replaceSymlink(target, filepath.Join(plan.StateDir, "bin", "udhcpc-hook")); err != nil {
		return err
	}
	completion, err := backend.Completion(ctx)
	if err != nil {
		return fmt.Errorf("install Bash completion: %w", err)
	}
	if err := atomicfile.Write(completionPath, completion, filemode.SharedFile); err != nil {
		return fmt.Errorf("install Bash completion: %w", err)
	}

	return nil
}

func activateService(ctx context.Context) error {
	connection, err := systemd.NewSystemConnectionContext(ctx)
	if err != nil {
		return fmt.Errorf("connect to systemd: %w", err)
	}
	defer connection.Close()
	// systemd keeps an enablement link whose target has the unit's name, even
	// when that target was the v4 unit under /lib that dpkg removed.
	if err := replaceSymlink(unitPath, serviceEnablementLinkPath); err != nil {
		return err
	}
	if err := connection.ReloadContext(ctx); err != nil {
		return fmt.Errorf("reload systemd: %w", err)
	}
	if _, _, err := connection.EnableUnitFilesContext(ctx, []string{unitPath}, false, true); err != nil {
		return fmt.Errorf("enable service: %w", err)
	}

	return restartInstalledService(ctx, connection)
}

func restartInstalledService(ctx context.Context, connection service.SystemdUnitJobConnection) error {
	if err := service.Restart(ctx, connection, service.Unit); err != nil {
		return fmt.Errorf("activate the installed service: %w", err)
	}

	return nil
}
