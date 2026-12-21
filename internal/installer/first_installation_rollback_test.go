package installer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kjanat/udm-iptv/internal/config/configtest"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

const firstInstallationLegacyConfiguration = "IPTV_WAN_INTERFACE=eth8\nIPTV_WAN_VLAN=4\n"

func recordedStageName(t *testing.T, stage func(*recordingBackend, context.Context, Plan) error) string {
	t.Helper()
	probe := &recordingBackend{}
	if err := stage(probe, t.Context(), Plan{}); err != nil {
		t.Fatal(err)
	}
	return probe.actions[0]
}

type firstInstallationTestLayout struct {
	stateDir, configPath, executable, previousExecutable, unit, enablementLink string
	tmpfiles, completion, command, hook, runtime                               string
	legacyDaemon, legacyConfiguration, legacyNetworkHandover, packageMarker    string
	legacyUnit, buildOutput                                                    string
}

func newFirstInstallationTestLayout(t *testing.T) firstInstallationTestLayout {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "data", "udm-iptv")
	if err := os.MkdirAll(stateDir, filemode.PrivateDir); err != nil {
		t.Fatal(err)
	}
	return firstInstallationTestLayout{
		stateDir:              stateDir,
		configPath:            filepath.Join(stateDir, "config.json"),
		executable:            filepath.Join(stateDir, "bin", "udm-iptv"),
		previousExecutable:    filepath.Join(stateDir, "bin", ".udm-iptv.previous"),
		unit:                  filepath.Join(root, "etc", "systemd", "system", "udm-iptv.service"),
		enablementLink:        filepath.Join(root, "etc", "systemd", "system", "multi-user.target.wants", "udm-iptv.service"),
		tmpfiles:              filepath.Join(root, "etc", "tmpfiles.d", "udm-iptv.conf"),
		completion:            filepath.Join(root, "etc", "bash_completion.d", "udm-iptv"),
		command:               filepath.Join(root, "usr", "local", "bin", "udm-iptv"),
		hook:                  filepath.Join(stateDir, "bin", "udhcpc-hook"),
		runtime:               filepath.Join(stateDir, "runtime"),
		legacyDaemon:          filepath.Join(root, "usr", "lib", "udm-iptv", "udm-iptvd"),
		legacyConfiguration:   filepath.Join(root, "etc", "udm-iptv.conf"),
		legacyNetworkHandover: filepath.Join(stateDir, legacyNetworkPending),
		packageMarker:         filepath.Join(root, "usr", "share", "udm-iptv", "go-package"),
		legacyUnit:            filepath.Join(root, "lib", "systemd", "system", "udm-iptv.service"),
		buildOutput:           filepath.Join(root, "build", "udm-iptv"),
	}
}

func (layout firstInstallationTestLayout) plan() Plan {
	return Plan{
		Config: configtest.Custom(), ConfigPath: layout.configPath, StateDir: layout.stateDir,
		Executable: layout.buildOutput, SaveConfig: true,
	}
}

func (layout firstInstallationTestLayout) managedPaths() []string {
	return []string{
		layout.executable, layout.configPath, layout.unit, layout.tmpfiles, layout.completion,
		layout.command, layout.hook, layout.runtime, layout.enablementLink,
	}
}

func (layout firstInstallationTestLayout) writtenPaths() []string {
	return slices.DeleteFunc(layout.managedPaths(), func(path string) bool { return path == layout.enablementLink })
}

func (layout firstInstallationTestLayout) installLegacyPackage(t *testing.T) {
	t.Helper()
	writeRecoveryFixture(t, layout.legacyDaemon, "v4 daemon", filemode.Executable)
	writeRecoveryFixture(t, layout.legacyConfiguration, firstInstallationLegacyConfiguration, filemode.PrivateFile)
	if err := replaceSymlink(layout.legacyUnit, layout.enablementLink); err != nil {
		t.Fatal(err)
	}
}

type firstInstallationTestBackend struct {
	recordingBackend

	t              *testing.T
	layout         firstInstallationTestLayout
	stopFailure    error
	unloadFailure  error
	recoverySteps  []string
	executableData string
}

func newFirstInstallationTestBackend(t *testing.T, layout firstInstallationTestLayout, failingStage string) *firstInstallationTestBackend {
	t.Helper()
	return &firstInstallationTestBackend{fail: failingStage, t: t, layout: layout, executableData: "v5"}
}

func (backend *firstInstallationTestBackend) Begin(_ context.Context, plan Plan) (InstallationTransaction, error) {
	paths := firstInstallationManagedPaths(backend.layout.managedPaths(), installedExecutable(plan), backend.layout.packageMarker)
	return beginFirstInstallationRollback(plan.StateDir, paths, firstInstallationRollback{
		unitPath:                  backend.layout.unit,
		previousExecutablePath:    backend.layout.previousExecutable,
		legacyDaemonPath:          backend.layout.legacyDaemon,
		legacyNetworkHandoverPath: backend.layout.legacyNetworkHandover,
		stopInstalledService:      backend.stopInstalledService,
		unloadRemovedServiceUnit:  backend.unloadRemovedServiceUnit,
	})
}

func (backend *firstInstallationTestBackend) stopInstalledService(context.Context) error {
	if _, err := os.Lstat(backend.layout.unit); err != nil {
		backend.t.Errorf("service stopped after its unit was removed: %v", err)
	}
	backend.recoverySteps = append(backend.recoverySteps, "stop")
	return backend.stopFailure
}

func (backend *firstInstallationTestBackend) unloadRemovedServiceUnit(context.Context) error {
	if _, err := os.Lstat(backend.layout.unit); !errors.Is(err, os.ErrNotExist) {
		backend.t.Errorf("systemd reloaded before the unit was removed: %v", err)
	}
	backend.recoverySteps = append(backend.recoverySteps, "unload")
	return backend.unloadFailure
}

func (backend *firstInstallationTestBackend) write(path, contents string) {
	backend.t.Helper()
	writeRecoveryFixture(backend.t, path, contents, filemode.PrivateFile)
}

func (backend *firstInstallationTestBackend) link(target, path string) {
	backend.t.Helper()
	if err := replaceSymlink(target, path); err != nil {
		backend.t.Fatal(err)
	}
}

func (backend *firstInstallationTestBackend) PreserveRuntime(ctx context.Context, plan Plan) error {
	backend.write(filepath.Join(backend.layout.runtime, "improxy", "program"), "proxy")
	return backend.recordingBackend.PreserveRuntime(ctx, plan)
}

func (backend *firstInstallationTestBackend) SaveConfig(ctx context.Context, plan Plan) error {
	backend.write(backend.layout.configPath, "v5 configuration")
	return backend.recordingBackend.SaveConfig(ctx, plan)
}

func (backend *firstInstallationTestBackend) RemoveLegacy(ctx context.Context, plan Plan) error {
	if regularFile(backend.layout.legacyDaemon) {
		backend.write(backend.layout.legacyNetworkHandover, firstInstallationLegacyConfiguration)
		if err := os.Remove(backend.layout.legacyDaemon); err != nil {
			backend.t.Fatal(err)
		}
	}
	return backend.recordingBackend.RemoveLegacy(ctx, plan)
}

func (backend *firstInstallationTestBackend) CopyBinary(ctx context.Context, plan Plan) error {
	backend.write(backend.layout.executable, backend.executableData)
	return backend.recordingBackend.CopyBinary(ctx, plan)
}

func (backend *firstInstallationTestBackend) WriteFiles(ctx context.Context, plan Plan) error {
	backend.write(backend.layout.unit, "[Unit]\n")
	backend.write(backend.layout.tmpfiles, "L+ command\n")
	backend.write(backend.layout.completion, "complete\n")
	backend.link(backend.layout.executable, backend.layout.command)
	backend.link(backend.layout.executable, backend.layout.hook)
	return backend.recordingBackend.WriteFiles(ctx, plan)
}

func (backend *firstInstallationTestBackend) Activate(ctx context.Context, plan Plan) error {
	backend.link(backend.layout.unit, backend.layout.enablementLink)
	return backend.recordingBackend.Activate(ctx, plan)
}

func assertPathsAbsent(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s survived the rollback: %v", path, err)
		}
	}
}

func assertPathsPresent(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("%s is missing: %v", path, err)
		}
	}
}

func installationRecoveryDirectories(t *testing.T, stateDir string) []string {
	t.Helper()
	directories, err := filepath.Glob(filepath.Join(stateDir, ".install-recovery-*"))
	if err != nil {
		t.Fatal(err)
	}
	return directories
}

func assertNoInstallationRecoveryDirectory(t *testing.T, stateDir string) {
	t.Helper()
	if directories := installationRecoveryDirectories(t, stateDir); len(directories) != 0 {
		t.Errorf("installation recovery directories survived: %q", directories)
	}
}

func assertLink(t *testing.T, path, target string) {
	t.Helper()
	if got, err := os.Readlink(path); err != nil || got != target {
		t.Errorf("%s links to %q (%v), want %q", path, got, err, target)
	}
}

func wantedRecoverySteps(t *testing.T, stages []string, failingStage string) []string {
	t.Helper()
	if slices.Index(stages, failingStage) < slices.Index(stages, recordedStageName(t, (*recordingBackend).WriteFiles)) {
		return nil
	}
	return []string{"stop", "unload"}
}

func TestSystemBackendBeginsARollbackForAFirstInstallation(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	plan := Plan{ConfigPath: filepath.Join(stateDir, "config.json"), StateDir: stateDir, Executable: filepath.Join(stateDir, "build")}
	transaction, err := SystemBackend{}.Begin(t.Context(), plan)
	if err != nil {
		t.Fatal(err)
	}
	if transaction.finish == nil {
		t.Fatal("a first installation began without a rollback")
	}
	if err := transaction.finish(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	assertNoInstallationRecoveryDirectory(t, stateDir)
}

func TestFailedFirstInstallationUndoesEveryStage(t *testing.T) {
	t.Parallel()
	stages := transactionalStageNames(newFirstInstallationTestLayout(t).plan())
	for index, stage := range stages {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			layout := newFirstInstallationTestLayout(t)
			backend := newFirstInstallationTestBackend(t, layout, stage)
			err := layout.plan().Execute(t.Context(), backend)
			if !errors.Is(err, errInjectedPlanStep) || errors.Is(err, errFirstInstallationRolledBack) != (index > 0) {
				t.Fatalf("error: %v", err)
			}
			if errors.Is(err, errLegacyPackageStillInstalled) || errors.Is(err, errLegacyPackageRemovedAndIPTVStopped) {
				t.Fatalf("a fresh installation reported a v4 package: %v", err)
			}
			assertPathsAbsent(t, layout.managedPaths()...)
			assertNoInstallationRecoveryDirectory(t, layout.stateDir)
			if want := wantedRecoverySteps(t, stages, stage); !slices.Equal(backend.recoverySteps, want) {
				t.Fatalf("recovery steps = %q, want %q", backend.recoverySteps, want)
			}
		})
	}
}

func TestSuccessfulFirstInstallationDiscardsItsRollback(t *testing.T) {
	t.Parallel()
	layout := newFirstInstallationTestLayout(t)
	backend := newFirstInstallationTestBackend(t, layout, "")
	if err := layout.plan().Execute(t.Context(), backend); err != nil {
		t.Fatal(err)
	}
	assertPathsPresent(t, layout.managedPaths()...)
	assertNoInstallationRecoveryDirectory(t, layout.stateDir)
	if len(backend.recoverySteps) != 0 {
		t.Fatalf("a successful installation ran recovery steps %q", backend.recoverySteps)
	}
}

func TestFailedV4MigrationReportsTheV4PackageAndPreparesARetry(t *testing.T) {
	t.Parallel()
	stages := transactionalStageNames(newFirstInstallationTestLayout(t).plan())
	for index, stage := range stages[1:] {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			layout := newFirstInstallationTestLayout(t)
			layout.installLegacyPackage(t)
			backend := newFirstInstallationTestBackend(t, layout, stage)
			err := layout.plan().Execute(t.Context(), backend)
			removed := index+1 >= slices.Index(stages, recordedStageName(t, (*recordingBackend).RemoveLegacy))
			if !errors.Is(err, errInjectedPlanStep) || !errors.Is(err, errFirstInstallationRolledBack) ||
				errors.Is(err, errLegacyPackageRemovedAndIPTVStopped) != removed || errors.Is(err, errLegacyPackageStillInstalled) == removed {
				t.Fatalf("error: %v", err)
			}
			assertPathsAbsent(t, layout.writtenPaths()...)
			assertLink(t, layout.enablementLink, layout.legacyUnit)
			assertRecoveryFixture(t, layout.legacyConfiguration, firstInstallationLegacyConfiguration, filemode.PrivateFile)
			if removed {
				assertPathsAbsent(t, layout.legacyDaemon)
				assertRecoveryFixture(t, layout.legacyNetworkHandover, firstInstallationLegacyConfiguration, filemode.PrivateFile)
			} else {
				assertPathsPresent(t, layout.legacyDaemon)
				assertPathsAbsent(t, layout.legacyNetworkHandover)
			}
			if want := wantedRecoverySteps(t, stages, stage); !slices.Equal(backend.recoverySteps, want) {
				t.Fatalf("recovery steps = %q, want %q", backend.recoverySteps, want)
			}

			retry := newFirstInstallationTestBackend(t, layout, "")
			if err := layout.plan().Execute(t.Context(), retry); err != nil {
				t.Fatalf("retry: %v", err)
			}
			assertPathsPresent(t, layout.managedPaths()...)
			assertPathsAbsent(t, layout.legacyDaemon)
			assertLink(t, layout.enablementLink, layout.unit)
			assertRecoveryFixture(t, layout.legacyNetworkHandover, firstInstallationLegacyConfiguration, filemode.PrivateFile)
		})
	}
}

func TestFailedPackageFirstInstallationLeavesThePackagedFiles(t *testing.T) {
	t.Parallel()
	for name, failingStage := range map[string]string{"activation fails": "Reload systemd, enable and restart service", "installation succeeds": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			layout := newFirstInstallationTestLayout(t)
			writeRecoveryFixture(t, layout.packageMarker, "Go package\n", filemode.SharedFile)
			writeRecoveryFixture(t, layout.executable, "packaged v5", filemode.Executable)
			writeRecoveryFixture(t, layout.previousExecutable, "older v5", filemode.Executable)
			writeRecoveryFixture(t, layout.configPath, "configured by postinst", filemode.PrivateFile)
			plan := layout.plan()
			plan.Executable, plan.SaveConfig = layout.executable, false
			backend := newFirstInstallationTestBackend(t, layout, failingStage)
			backend.executableData = "packaged v5"
			err := plan.Execute(t.Context(), backend)
			if (failingStage != "") != errors.Is(err, errFirstInstallationRolledBack) {
				t.Fatalf("error: %v", err)
			}
			assertRecoveryFixture(t, layout.executable, "packaged v5", filemode.PrivateFile)
			assertRecoveryFixture(t, layout.configPath, "configured by postinst", filemode.PrivateFile)
			assertPathsAbsent(t, layout.previousExecutable)
			assertNoInstallationRecoveryDirectory(t, layout.stateDir)
			if failingStage != "" {
				assertPathsAbsent(t, layout.unit, layout.tmpfiles, layout.completion, layout.command, layout.hook, layout.runtime, layout.enablementLink)
			}
		})
	}
}

func TestFailedFirstInstallationRollbackRetainsItsBackup(t *testing.T) {
	t.Parallel()
	layout := newFirstInstallationTestLayout(t)
	backend := newFirstInstallationTestBackend(t, layout, "Wait for stable proxy readiness")
	backend.stopFailure = errInjectedUninstallStep
	err := layout.plan().Execute(t.Context(), backend)
	if !errors.Is(err, errInjectedPlanStep) || !errors.Is(err, errInjectedUninstallStep) || errors.Is(err, errFirstInstallationRolledBack) {
		t.Fatalf("error: %v", err)
	}
	if directories := installationRecoveryDirectories(t, layout.stateDir); len(directories) != 1 {
		t.Fatalf("installation recovery directories = %q", directories)
	}
	assertPathsPresent(t, layout.unit)
	if !slices.Equal(backend.recoverySteps, []string{"stop"}) {
		t.Fatalf("recovery steps = %q", backend.recoverySteps)
	}
}

func TestFailedUnitUnloadAfterTheFirstInstallationRollbackDiscardsItsBackup(t *testing.T) {
	t.Parallel()
	layout := newFirstInstallationTestLayout(t)
	backend := newFirstInstallationTestBackend(t, layout, "Wait for stable proxy readiness")
	backend.unloadFailure = errInjectedUninstallStep
	err := layout.plan().Execute(t.Context(), backend)
	if !errors.Is(err, errInjectedPlanStep) || !errors.Is(err, errInjectedUninstallStep) || !errors.Is(err, errRestoredInstallationServiceFailed) {
		t.Fatalf("error: %v", err)
	}
	assertPathsAbsent(t, layout.managedPaths()...)
	assertNoInstallationRecoveryDirectory(t, layout.stateDir)
	if !slices.Equal(backend.recoverySteps, []string{"stop", "unload"}) {
		t.Fatalf("recovery steps = %q", backend.recoverySteps)
	}
}
