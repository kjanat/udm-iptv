package installer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	systemd "github.com/coreos/go-systemd/v22/dbus"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/filemode"
	"github.com/kjanat/udm-iptv/internal/service"
)

var errUnsupportedRecoveryFile = errors.New("installation recovery supports only files, directories and symlinks")

var errRestoredInstallationServiceFailed = errors.New("installation recovery restored the previous files and removed its backup, then the restored service failed")

// InstallationTransaction finalizes a replacement or a first installation.
// Its zero value finalizes nothing.
type InstallationTransaction struct {
	finish func(context.Context, error) error
}

func (transaction InstallationTransaction) settle(ctx context.Context, cause error) error {
	if transaction.finish == nil {
		return cause
	}
	return transaction.finish(ctx, cause)
}

type installationSnapshot struct {
	directory string
	paths     []recoveryPath
}

type recoveryPath struct {
	path    string
	present bool
}

var (
	errPackageRecordAhead                    = errors.New("dpkg lists the new package version while the previous executable runs, so fix the cause and run udm-iptv upgrade again")
	errRecoveryRestoresThePackagedExecutable = errors.New("no saved copy of the executable from before the package installation exists, so recovery restores the executable dpkg installed")
)

// previousExecutable is where the Debian preinst keeps the executable dpkg
// is about to replace, since postinst runs only after the new one is in place.
func previousExecutable(plan Plan) string {
	return filepath.Join(plan.StateDir, "bin", ".udm-iptv.previous")
}

// Begin snapshots a replaced or first installation before any stage mutates it. A
// package upgrade restores the executable from the preinst's copy. Without
// that copy, recovery restores the executable dpkg installed and says so.
func (backend SystemBackend) Begin(ctx context.Context, plan Plan) (InstallationTransaction, error) {
	if !Installed(plan.StateDir) {
		return beginSystemFirstInstallationRollback(plan)
	}
	if !plan.Replace {
		return InstallationTransaction{}, nil
	}
	packageRecord, err := QueryPackage(ctx)
	if err != nil {
		return InstallationTransaction{}, err
	}
	return beginReplacementRollback(plan.StateDir, installationManagedPaths(plan), packageRecord, replacementRollback{
		installedExecutablePath: installedExecutable(plan),
		previousExecutablePath:  previousExecutable(plan),
		stopReplacedService:     stopReplacementService,
		restartRestoredService:  backend.recoverInstallation,
	})
}

type replacementRollback struct {
	installedExecutablePath, previousExecutablePath string
	stopReplacedService, restartRestoredService     func(context.Context) error
}

type replacedExecutableRecovery struct {
	restoreSources map[string]string
	failureNotice  error
}

func beginReplacementRollback(stateDir string, paths []string, packageRecord PackageRecord, rollback replacementRollback) (InstallationTransaction, error) {
	recovery, err := planReplacedExecutableRecovery(packageRecord, rollback.installedExecutablePath, rollback.previousExecutablePath)
	if err != nil {
		return InstallationTransaction{}, err
	}
	snapshot, err := snapshotInstallation(stateDir, paths, recovery.restoreSources)
	if err != nil {
		return InstallationTransaction{}, err
	}
	return InstallationTransaction{finish: finishTransaction(snapshot, recovery, rollback.stopReplacedService, rollback.restartRestoredService)}, nil
}

func installationManagedPaths(plan Plan) []string {
	return []string{
		installedExecutable(plan), plan.ConfigPath, unitPath, tmpfilesPath, completionPath,
		commandPath, filepath.Join(plan.StateDir, "bin", "udhcpc-hook"),
		filepath.Join(plan.StateDir, "runtime"), serviceEnablementLinkPath,
	}
}

var (
	errFirstInstallationRolledBack        = errors.New("installation failed and its changes were undone")
	errLegacyPackageStillInstalled        = errors.New("the v4 package is still installed")
	errLegacyPackageRemovedAndIPTVStopped = errors.New("the v4 package is removed and IPTV is off until a new installation imports the v4 configuration and network handover")
)

type firstInstallationRollback struct {
	snapshot                                       installationSnapshot
	unitPath, previousExecutablePath               string
	legacyDaemonPath, legacyNetworkHandoverPath    string
	stopInstalledService, unloadRemovedServiceUnit func(context.Context) error
}

func firstInstallationManagedPaths(paths []string, executable, packageMarker string) []string {
	if !regularFile(packageMarker) {
		return paths
	}
	return slices.DeleteFunc(slices.Clone(paths), func(path string) bool { return path == executable })
}

func beginSystemFirstInstallationRollback(plan Plan) (InstallationTransaction, error) {
	paths := firstInstallationManagedPaths(installationManagedPaths(plan), installedExecutable(plan), goPackageMarkerPath)
	return beginFirstInstallationRollback(plan.StateDir, paths, firstInstallationRollback{
		unitPath:                  unitPath,
		previousExecutablePath:    previousExecutable(plan),
		legacyDaemonPath:          legacyDaemonPath,
		legacyNetworkHandoverPath: filepath.Join(plan.StateDir, legacyNetworkPending),
		stopInstalledService:      stopReplacementService,
		unloadRemovedServiceUnit:  unloadRemovedServiceUnit,
	})
}

func beginFirstInstallationRollback(stateDir string, paths []string, rollback firstInstallationRollback) (InstallationTransaction, error) {
	snapshot, err := snapshotInstallation(stateDir, paths, nil)
	if err != nil {
		return InstallationTransaction{}, err
	}
	rollback.snapshot = snapshot
	return InstallationTransaction{finish: rollback.finish}, nil
}

func (rollback firstInstallationRollback) finish(ctx context.Context, cause error) error {
	err := rollback.settle(ctx, cause)
	if removeErr := os.Remove(rollback.previousExecutablePath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		err = errors.Join(err, fmt.Errorf("remove the previous executable copy %s: %w", rollback.previousExecutablePath, removeErr))
	}
	return err
}

func (rollback firstInstallationRollback) settle(ctx context.Context, cause error) error {
	if cause == nil {
		return rollback.snapshot.discard()
	}
	stop, unload := skipRecoveryStep, skipRecoveryStep
	if _, err := os.Lstat(rollback.unitPath); !errors.Is(err, os.ErrNotExist) {
		stop, unload = rollback.stopInstalledService, rollback.unloadRemovedServiceUnit
	}
	if err := rollback.snapshot.rollBack(ctx, cause, stop, unload); err != nil {
		return err
	}
	return errors.Join(rollback.describeRouterState(cause), rollback.snapshot.discard())
}

func (rollback firstInstallationRollback) describeRouterState(cause error) error {
	switch {
	case regularFile(rollback.legacyDaemonPath):
		return fmt.Errorf("%w, and %w: %w", errFirstInstallationRolledBack, errLegacyPackageStillInstalled, cause)
	case regularFile(rollback.legacyNetworkHandoverPath):
		return fmt.Errorf("%w, and %w: %w", errFirstInstallationRolledBack, errLegacyPackageRemovedAndIPTVStopped, cause)
	default:
		return fmt.Errorf("%w: %w", errFirstInstallationRolledBack, cause)
	}
}

func skipRecoveryStep(context.Context) error { return nil }

// finishTransaction discards the snapshot on success and restores it on
// failure, then removes the preinst's copies either way. A restored package
// upgrade leaves dpkg's record ahead of the executable, which the error says.
func finishTransaction(snapshot installationSnapshot, recovery replacedExecutableRecovery, stop, recoverService func(context.Context) error) func(context.Context, error) error {
	return func(ctx context.Context, cause error) error {
		err := snapshot.finish(ctx, cause, stop, recoverService)
		if cause != nil && recovery.failureNotice != nil {
			err = errors.Join(err, recovery.failureNotice)
		}
		for _, source := range recovery.restoreSources {
			if removeErr := os.Remove(source); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				err = errors.Join(err, fmt.Errorf("remove the previous executable copy %s: %w", source, removeErr))
			}
		}
		return err
	}
}

// The Debian preinst saves the executable only when dpkg upgrades a regular file.
func planReplacedExecutableRecovery(packageRecord PackageRecord, installedExecutablePath, previousExecutablePath string) (replacedExecutableRecovery, error) {
	if !packageRecord.Owned() {
		return replacedExecutableRecovery{}, nil
	}
	if _, err := os.Stat(previousExecutablePath); errors.Is(err, os.ErrNotExist) {
		return replacedExecutableRecovery{failureNotice: errRecoveryRestoresThePackagedExecutable}, nil
	} else if err != nil {
		return replacedExecutableRecovery{}, fmt.Errorf("inspect the previous executable %s: %w", previousExecutablePath, err)
	}
	return replacedExecutableRecovery{
		restoreSources: map[string]string{installedExecutablePath: previousExecutablePath},
		failureNotice:  errPackageRecordAhead,
	}, nil
}

// snapshotInstallation copies each path aside. A path with an entry in
// sources is copied from there instead, and restored to the path.
func snapshotInstallation(stateDir string, paths []string, sources map[string]string) (installationSnapshot, error) {
	directory, err := os.MkdirTemp(stateDir, ".install-recovery-")
	if err != nil {
		return installationSnapshot{}, fmt.Errorf("create installation recovery directory: %w", err)
	}
	snapshot := installationSnapshot{directory: directory}
	for index, path := range paths {
		source := path
		if replacement, ok := sources[path]; ok {
			source = replacement
		}
		info, err := os.Lstat(source)
		present := !errors.Is(err, os.ErrNotExist)
		if err == nil && info.IsDir() && path != filepath.Join(stateDir, "runtime") {
			return installationSnapshot{}, errors.Join(fmt.Errorf("%w: %s", errStateFileIsDirectory, path), os.RemoveAll(directory))
		}
		if present {
			err = copyRecoveryPath(source, snapshot.entry(index))
		}
		if present && err != nil {
			return installationSnapshot{}, errors.Join(err, os.RemoveAll(directory))
		}
		snapshot.paths = append(snapshot.paths, recoveryPath{path: path, present: present})
	}
	return snapshot, nil
}

func (snapshot installationSnapshot) entry(index int) string {
	return filepath.Join(snapshot.directory, strconv.Itoa(index))
}

func (snapshot installationSnapshot) restore() error {
	for index, entry := range snapshot.paths {
		if err := os.RemoveAll(entry.path); err != nil {
			return fmt.Errorf("remove rejected installation path %s: %w", entry.path, err)
		}
		if entry.present {
			if err := copyRecoveryPath(snapshot.entry(index), entry.path); err != nil {
				return fmt.Errorf("restore installation path %s: %w", entry.path, err)
			}
		}
	}
	return nil
}

func (snapshot installationSnapshot) finish(ctx context.Context, cause error, stop, recoverService func(context.Context) error) error {
	if cause == nil {
		return snapshot.discard()
	}
	if err := snapshot.rollBack(ctx, cause, stop, recoverService); err != nil {
		return err
	}
	return errors.Join(fmt.Errorf("installation failed and previous installation was restored: %w", cause), snapshot.discard())
}

func (snapshot installationSnapshot) rollBack(ctx context.Context, cause error, stop, recoverService func(context.Context) error) error {
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	for _, recoverStep := range []func(context.Context) error{
		stop,
		func(context.Context) error { return snapshot.restore() },
	} {
		if err := recoverStep(recovery); err != nil {
			return errors.Join(cause, fmt.Errorf("installation recovery failed; backup retained at %s: %w", snapshot.directory, err))
		}
	}
	if err := recoverService(recovery); err != nil {
		return errors.Join(cause, fmt.Errorf("%w: %w", errRestoredInstallationServiceFailed, err), snapshot.discard())
	}
	return nil
}

func (snapshot installationSnapshot) discard() error {
	if err := os.RemoveAll(snapshot.directory); err != nil {
		return fmt.Errorf("remove installation recovery directory %s: %w", snapshot.directory, err)
	}
	return nil
}

func stopReplacementService(ctx context.Context) error {
	connection, err := systemd.NewSystemConnectionContext(ctx)
	if err != nil {
		return fmt.Errorf("connect to systemd for installation recovery: %w", err)
	}
	defer connection.Close()
	if err := service.Stop(ctx, connection, service.Unit); err != nil && !service.NoSuchUnit(err) {
		return fmt.Errorf("stop rejected installation: %w", err)
	}
	return nil
}

func unloadRemovedServiceUnit(ctx context.Context) error {
	connection, err := systemd.NewSystemConnectionContext(ctx)
	if err != nil {
		return fmt.Errorf("connect to systemd for installation recovery: %w", err)
	}
	defer connection.Close()
	if err := connection.ResetFailedUnitContext(ctx, service.Unit); err != nil && !service.NoSuchUnit(err) {
		return fmt.Errorf("reset the failed state of the rejected installation: %w", err)
	}
	if err := connection.ReloadContext(ctx); err != nil {
		return fmt.Errorf("reload systemd after removing the rejected unit: %w", err)
	}
	return nil
}

func (backend SystemBackend) recoverInstallation(ctx context.Context) error {
	connection, err := systemd.NewSystemConnectionContext(ctx)
	if err != nil {
		return fmt.Errorf("connect to systemd for installation recovery: %w", err)
	}
	defer connection.Close()
	if err := connection.ReloadContext(ctx); err != nil {
		return fmt.Errorf("reload restored unit: %w", err)
	}
	if err := service.Restart(ctx, connection, service.Unit); err != nil {
		return fmt.Errorf("restart restored installation: %w", err)
	}
	return backend.Health(ctx)
}

func copyRecoveryPath(source, target string) error {
	info, err := os.Lstat(source)
	if err != nil {
		return fmt.Errorf("inspect recovery source %s: %w", source, err)
	}
	switch {
	case info.Mode().IsRegular():
		return copyRecoveryFile(source, target, info.Mode().Perm())
	case info.Mode()&os.ModeSymlink != 0:
		return copyRecoveryLink(source, target)
	case info.IsDir():
		return copyRecoveryDirectory(source, target, info.Mode().Perm())
	default:
		return fmt.Errorf("%w: %s", errUnsupportedRecoveryFile, source)
	}
}

func copyRecoveryFile(source, target string, mode os.FileMode) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return fmt.Errorf("read recovery source %s: %w", source, err)
	}
	if err := atomicfile.Write(target, data, mode); err != nil {
		return fmt.Errorf("write recovery file %s: %w", target, err)
	}
	return nil
}

func copyRecoveryLink(source, target string) error {
	link, err := os.Readlink(source)
	if err != nil {
		return fmt.Errorf("read recovery link %s: %w", source, err)
	}
	if err := os.MkdirAll(filepath.Dir(target), filemode.PrivateDir); err != nil {
		return fmt.Errorf("create recovery link directory: %w", err)
	}
	if err := os.Symlink(link, target); err != nil {
		return fmt.Errorf("write recovery link %s: %w", target, err)
	}
	return nil
}

func copyRecoveryDirectory(source, target string, mode os.FileMode) error {
	if err := os.MkdirAll(target, mode); err != nil {
		return fmt.Errorf("create recovery directory %s: %w", target, err)
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return fmt.Errorf("read recovery directory %s: %w", source, err)
	}
	for _, entry := range entries {
		if err := copyRecoveryPath(filepath.Join(source, entry.Name()), filepath.Join(target, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}
