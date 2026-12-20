package installer

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/kjanat/udm-iptv/internal/filemode"
)

var installedPackageRecord = PackageRecord{Status: "installed", Version: "5.1.0"}

type replacementTestBackend struct {
	*firstInstallationTestBackend

	packageRecord  PackageRecord
	restartFailure error
}

func newReplacementTestBackend(t *testing.T, layout firstInstallationTestLayout, packageRecord PackageRecord, failingStage string) replacementTestBackend {
	t.Helper()
	return replacementTestBackend{firstInstallationTestBackend: newFirstInstallationTestBackend(t, layout, failingStage), packageRecord: packageRecord}
}

func (backend replacementTestBackend) Begin(_ context.Context, plan Plan) (InstallationTransaction, error) {
	return beginReplacementRollback(plan.StateDir, backend.layout.managedPaths(), backend.packageRecord, replacementRollback{
		installedExecutablePath: backend.layout.executable,
		previousExecutablePath:  backend.layout.previousExecutable,
		stopReplacedService:     backend.stopInstalledService,
		restartRestoredService:  backend.restartRestoredService,
	})
}

func (backend replacementTestBackend) restartRestoredService(context.Context) error {
	backend.recoverySteps = append(backend.recoverySteps, "restart")
	return backend.restartFailure
}

func (layout firstInstallationTestLayout) installReplacedInstallation(t *testing.T) {
	t.Helper()
	writeRecoveryFixture(t, layout.executable, "installed v5", filemode.PrivateFile)
	writeRecoveryFixture(t, layout.configPath, "installed configuration", filemode.PrivateFile)
	writeRecoveryFixture(t, layout.unit, "[Unit]\ninstalled\n", filemode.PrivateFile)
	writeRecoveryFixture(t, layout.tmpfiles, "installed tmpfiles rule\n", filemode.PrivateFile)
	writeRecoveryFixture(t, layout.completion, "installed completion\n", filemode.PrivateFile)
	writeRecoveryFixture(t, filepath.Join(layout.runtime, "improxy", "program"), "installed proxy", filemode.PrivateFile)
	for path, target := range map[string]string{layout.command: layout.executable, layout.hook: layout.executable, layout.enablementLink: layout.unit} {
		if err := replaceSymlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
}

func (layout firstInstallationTestLayout) replacementPlan() Plan {
	plan := layout.plan()
	plan.Replace = true
	return plan
}

func assertReplacedInstallationRestored(t *testing.T, layout firstInstallationTestLayout, executable string) {
	t.Helper()
	assertRecoveryFixture(t, layout.executable, executable, filemode.PrivateFile)
	assertRecoveryFixture(t, layout.configPath, "installed configuration", filemode.PrivateFile)
	assertRecoveryFixture(t, layout.unit, "[Unit]\ninstalled\n", filemode.PrivateFile)
	assertRecoveryFixture(t, layout.tmpfiles, "installed tmpfiles rule\n", filemode.PrivateFile)
	assertRecoveryFixture(t, layout.completion, "installed completion\n", filemode.PrivateFile)
	assertRecoveryFixture(t, filepath.Join(layout.runtime, "improxy", "program"), "installed proxy", filemode.PrivateFile)
	assertLink(t, layout.command, layout.executable)
	assertLink(t, layout.hook, layout.executable)
	assertLink(t, layout.enablementLink, layout.unit)
}

func TestFailedReplacementRestoresTheInstallationAndExplainsTheExecutable(t *testing.T) {
	t.Parallel()
	healthCheck := "Wait for stable proxy readiness"
	for name, scenario := range map[string]struct {
		packageRecord      PackageRecord
		previousExecutable string
		restoredExecutable string
		failingStage       string
		failureNotice      error
	}{
		"dpkg owns the installation and the preinst saved no copy": {
			packageRecord: installedPackageRecord, restoredExecutable: "installed v5", failingStage: healthCheck,
			failureNotice: errRecoveryRestoresThePackagedExecutable,
		},
		"dpkg upgraded the installation and the preinst saved a copy": {
			packageRecord: installedPackageRecord, previousExecutable: "older v5", restoredExecutable: "older v5", failingStage: healthCheck,
			failureNotice: errPackageRecordAhead,
		},
		"a standalone installation fails its health check": {restoredExecutable: "installed v5", failingStage: healthCheck},
		"a standalone installation fails to write its files": {
			restoredExecutable: "installed v5", failingStage: "Write service, links, tmpfiles rule and shell completion",
		},
		"a standalone installation fails to activate": {
			restoredExecutable: "installed v5", failingStage: "Reload systemd, enable and restart service",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			layout := newFirstInstallationTestLayout(t)
			layout.installReplacedInstallation(t)
			if scenario.previousExecutable != "" {
				writeRecoveryFixture(t, layout.previousExecutable, scenario.previousExecutable, filemode.PrivateFile)
			}
			backend := newReplacementTestBackend(t, layout, scenario.packageRecord, scenario.failingStage)
			err := layout.replacementPlan().Execute(t.Context(), backend)
			if !errors.Is(err, errInjectedPlanStep) || errors.Is(err, errFirstInstallationRolledBack) {
				t.Fatalf("error: %v", err)
			}
			for _, notice := range []error{errRecoveryRestoresThePackagedExecutable, errPackageRecordAhead} {
				if errors.Is(err, notice) != errors.Is(notice, scenario.failureNotice) {
					t.Fatalf("notice %q: %v", notice, err)
				}
			}
			assertReplacedInstallationRestored(t, layout, scenario.restoredExecutable)
			assertPathsAbsent(t, layout.previousExecutable)
			assertNoInstallationRecoveryDirectory(t, layout.stateDir)
			if !slices.Equal(backend.recoverySteps, []string{"stop", "restart"}) {
				t.Fatalf("recovery steps = %q", backend.recoverySteps)
			}
		})
	}
}

func TestFailedRestartOfTheRestoredPackageReplacementDiscardsItsSnapshot(t *testing.T) {
	t.Parallel()
	layout := newFirstInstallationTestLayout(t)
	layout.installReplacedInstallation(t)
	backend := newReplacementTestBackend(t, layout, installedPackageRecord, "Reload systemd, enable and restart service")
	backend.restartFailure = errInjectedUninstallStep
	err := layout.replacementPlan().Execute(t.Context(), backend)
	for _, want := range []error{errInjectedPlanStep, errInjectedUninstallStep, errRestoredInstallationServiceFailed, errRecoveryRestoresThePackagedExecutable} {
		if !errors.Is(err, want) {
			t.Fatalf("error lacks %q: %v", want, err)
		}
	}
	assertReplacedInstallationRestored(t, layout, "installed v5")
	assertNoInstallationRecoveryDirectory(t, layout.stateDir)
	if !slices.Equal(backend.recoverySteps, []string{"stop", "restart"}) {
		t.Fatalf("recovery steps = %q", backend.recoverySteps)
	}
}

func TestSuccessfulPackageReplacementWithoutThePreviousCopyDiscardsItsSnapshot(t *testing.T) {
	t.Parallel()
	layout := newFirstInstallationTestLayout(t)
	layout.installReplacedInstallation(t)
	backend := newReplacementTestBackend(t, layout, installedPackageRecord, "")
	if err := layout.replacementPlan().Execute(t.Context(), backend); err != nil {
		t.Fatal(err)
	}
	assertRecoveryFixture(t, layout.executable, "v5", filemode.PrivateFile)
	assertRecoveryFixture(t, layout.configPath, "v5 configuration", filemode.PrivateFile)
	assertNoInstallationRecoveryDirectory(t, layout.stateDir)
	if len(backend.recoverySteps) != 0 {
		t.Fatalf("a successful replacement ran recovery steps %q", backend.recoverySteps)
	}
}

func TestPackageReplacementStopsWhenThePreviousCopyIsUnreadable(t *testing.T) {
	t.Parallel()
	layout := newFirstInstallationTestLayout(t)
	layout.installReplacedInstallation(t)
	layout.previousExecutable = filepath.Join(layout.configPath, ".udm-iptv.previous")
	backend := newReplacementTestBackend(t, layout, installedPackageRecord, "")
	err := layout.replacementPlan().Execute(t.Context(), backend)
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("error: %v", err)
	}
	if !slices.Equal(backend.actions, []string{recordedStageName(t, (*recordingBackend).Preflight)}) {
		t.Fatalf("stages after the failed recovery plan: %q", backend.actions)
	}
	assertReplacedInstallationRestored(t, layout, "installed v5")
	assertNoInstallationRecoveryDirectory(t, layout.stateDir)
}
