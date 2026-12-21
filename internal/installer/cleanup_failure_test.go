package installer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

type leftoverCleanupTestPaths struct {
	obsoleteRestoreUnit, packageConfiguration, packageConfigurationBackup, networkHandover string
}

func newLeftoverCleanupTestPaths(layout firstInstallationTestLayout) leftoverCleanupTestPaths {
	return leftoverCleanupTestPaths{
		obsoleteRestoreUnit:        filepath.Join(filepath.Dir(layout.unit), obsoleteRestoreUnitName),
		packageConfiguration:       layout.legacyConfiguration,
		packageConfigurationBackup: filepath.Join(layout.stateDir, legacyConfigurationBackupName),
		networkHandover:            layout.legacyNetworkHandover,
	}
}

func (paths leftoverCleanupTestPaths) seed(t *testing.T) {
	t.Helper()
	writeRecoveryFixture(t, paths.obsoleteRestoreUnit, "[Unit]\nrestore\n", filemode.PrivateFile)
	writeRecoveryFixture(t, paths.packageConfiguration, firstInstallationLegacyConfiguration, filemode.PrivateFile)
	writeRecoveryFixture(t, paths.networkHandover, firstInstallationLegacyConfiguration, filemode.PrivateFile)
}

type leftoverCleanupTestBackend struct {
	Backend

	paths leftoverCleanupTestPaths
}

func (backend leftoverCleanupTestBackend) Cleanup(ctx context.Context, plan Plan) error {
	for _, leftover := range []string{backend.paths.obsoleteRestoreUnit, backend.paths.networkHandover} {
		if err := os.Remove(leftover); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove obsolete installation file %s: %w", leftover, err)
		}
	}
	data, err := os.ReadFile(backend.paths.packageConfiguration)
	if err != nil {
		return fmt.Errorf("read package configuration: %w", err)
	}
	if err := atomicfile.Write(backend.paths.packageConfigurationBackup, data, filemode.PrivateFile); err != nil {
		return fmt.Errorf("back up package configuration: %w", err)
	}
	if err := backend.Backend.Cleanup(ctx, plan); err != nil {
		return fmt.Errorf("remove package configuration %s: %w", backend.paths.packageConfiguration, err)
	}
	if err := os.Remove(backend.paths.packageConfiguration); err != nil {
		return fmt.Errorf("remove package configuration: %w", err)
	}
	return nil
}

func cleanupStageName(t *testing.T) string {
	t.Helper()
	return recordedStageName(t, (*recordingBackend).Cleanup)
}

func assertCommittedInstallationReportsTheFailedCleanup(t *testing.T, err error, paths leftoverCleanupTestPaths) {
	t.Helper()
	if !errors.Is(err, errInjectedPlanStep) || !errors.Is(err, errNewInstallationRunsButLeftoverCleanupFailed) {
		t.Fatalf("error: %v", err)
	}
	for _, rollback := range []error{
		errFirstInstallationRolledBack, errLegacyPackageStillInstalled, errLegacyPackageRemovedAndIPTVStopped,
		errPackageRecordAhead, errRecoveryRestoresThePackagedExecutable,
	} {
		if errors.Is(err, rollback) {
			t.Fatalf("a committed installation reported a rollback: %v", err)
		}
	}
	assertPathsAbsent(t, paths.obsoleteRestoreUnit, paths.networkHandover)
	assertRecoveryFixture(t, paths.packageConfigurationBackup, firstInstallationLegacyConfiguration, filemode.PrivateFile)
	assertRecoveryFixture(t, paths.packageConfiguration, firstInstallationLegacyConfiguration, filemode.PrivateFile)
}

func assertRetryFinishesTheCleanup(t *testing.T, plan Plan, retry Backend, paths leftoverCleanupTestPaths) {
	t.Helper()
	if err := plan.Execute(t.Context(), leftoverCleanupTestBackend{Backend: retry, paths: paths}); err != nil {
		t.Fatalf("retry: %v", err)
	}
	assertPathsAbsent(t, paths.obsoleteRestoreUnit, paths.networkHandover, paths.packageConfiguration)
	assertRecoveryFixture(t, paths.packageConfigurationBackup, firstInstallationLegacyConfiguration, filemode.PrivateFile)
}

func TestFirstInstallationCleanupFailureLeavesTheNewInstallationRunning(t *testing.T) {
	t.Parallel()
	for name, scenario := range map[string]struct {
		prepare             func(*testing.T, firstInstallationTestLayout, *Plan)
		installedExecutable string
	}{
		"v4 migration": {
			prepare: func(t *testing.T, layout firstInstallationTestLayout, _ *Plan) {
				t.Helper()
				layout.installLegacyPackage(t)
			},
			installedExecutable: "v5",
		},
		"package first installation": {
			prepare: func(t *testing.T, layout firstInstallationTestLayout, plan *Plan) {
				t.Helper()
				writeRecoveryFixture(t, layout.packageMarker, "Go package\n", filemode.SharedFile)
				writeRecoveryFixture(t, layout.executable, "packaged v5", filemode.Executable)
				writeRecoveryFixture(t, layout.previousExecutable, "older v5", filemode.Executable)
				writeRecoveryFixture(t, layout.configPath, "configured by postinst", filemode.PrivateFile)
				plan.Executable, plan.SaveConfig = layout.executable, false
			},
			installedExecutable: "packaged v5",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			layout := newFirstInstallationTestLayout(t)
			plan := layout.plan()
			scenario.prepare(t, layout, &plan)
			paths := newLeftoverCleanupTestPaths(layout)
			paths.seed(t)
			backend := newFirstInstallationTestBackend(t, layout, cleanupStageName(t))
			backend.executableData = scenario.installedExecutable

			err := plan.Execute(t.Context(), leftoverCleanupTestBackend{Backend: backend, paths: paths})
			assertCommittedInstallationReportsTheFailedCleanup(t, err, paths)
			assertPathsPresent(t, layout.managedPaths()...)
			assertRecoveryFixture(t, layout.executable, scenario.installedExecutable, filemode.PrivateFile)
			assertLink(t, layout.enablementLink, layout.unit)
			assertPathsAbsent(t, layout.previousExecutable)
			assertNoInstallationRecoveryDirectory(t, layout.stateDir)
			if len(backend.recoverySteps) != 0 {
				t.Fatalf("a committed installation ran recovery steps %q", backend.recoverySteps)
			}

			retry := newFirstInstallationTestBackend(t, layout, "")
			retry.executableData = scenario.installedExecutable
			assertRetryFinishesTheCleanup(t, plan, retry, paths)
			assertPathsPresent(t, layout.managedPaths()...)
			assertNoInstallationRecoveryDirectory(t, layout.stateDir)
		})
	}
}

func TestReplacementCleanupFailureLeavesTheNewInstallationRunning(t *testing.T) {
	t.Parallel()
	for name, scenario := range map[string]struct {
		packageRecord      PackageRecord
		previousExecutable string
	}{
		"a standalone installation":                                   {},
		"dpkg owns the installation and the preinst saved no copy":    {packageRecord: installedPackageRecord},
		"dpkg upgraded the installation and the preinst saved a copy": {packageRecord: installedPackageRecord, previousExecutable: "older v5"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			layout := newFirstInstallationTestLayout(t)
			layout.installReplacedInstallation(t)
			if scenario.previousExecutable != "" {
				writeRecoveryFixture(t, layout.previousExecutable, scenario.previousExecutable, filemode.PrivateFile)
			}
			paths := newLeftoverCleanupTestPaths(layout)
			paths.seed(t)
			backend := newReplacementTestBackend(t, layout, scenario.packageRecord, cleanupStageName(t))

			err := layout.replacementPlan().Execute(t.Context(), leftoverCleanupTestBackend{Backend: backend, paths: paths})
			assertCommittedInstallationReportsTheFailedCleanup(t, err, paths)
			assertRecoveryFixture(t, layout.executable, "v5", filemode.PrivateFile)
			assertRecoveryFixture(t, layout.configPath, "v5 configuration", filemode.PrivateFile)
			assertRecoveryFixture(t, layout.unit, "[Unit]\n", filemode.PrivateFile)
			assertPathsAbsent(t, layout.previousExecutable)
			assertNoInstallationRecoveryDirectory(t, layout.stateDir)
			if len(backend.recoverySteps) != 0 {
				t.Fatalf("a committed replacement ran recovery steps %q", backend.recoverySteps)
			}

			assertRetryFinishesTheCleanup(t, layout.replacementPlan(), newReplacementTestBackend(t, layout, scenario.packageRecord, ""), paths)
			assertRecoveryFixture(t, layout.executable, "v5", filemode.PrivateFile)
			assertNoInstallationRecoveryDirectory(t, layout.stateDir)
		})
	}
}

type commitOrderTestBackend struct {
	recordingBackend

	commitFailure error
	commitCause   error
}

const commitOrderTestCommit = "commit the installation transaction"

func (backend *commitOrderTestBackend) Begin(context.Context, Plan) (InstallationTransaction, error) {
	return InstallationTransaction{finish: func(_ context.Context, cause error) error {
		backend.actions = append(backend.actions, commitOrderTestCommit)
		backend.commitCause = cause
		return errors.Join(cause, backend.commitFailure)
	}}, nil
}

func TestHealthCommitsTheInstallationBeforeCleanup(t *testing.T) {
	t.Parallel()
	health := recordedStageName(t, (*recordingBackend).CheckHealth)
	for name, scenario := range map[string]struct {
		failingStage  string
		commitFailure error
	}{
		"cleanup succeeds": {},
		"cleanup fails":    {failingStage: cleanupStageName(t)},
		"the commit fails and cleanup still runs": {commitFailure: errInjectedUninstallStep},
		"the commit and cleanup both fail":        {failingStage: cleanupStageName(t), commitFailure: errInjectedUninstallStep},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := &commitOrderTestBackend{commitFailure: scenario.commitFailure}
			backend.fail = scenario.failingStage
			err := testPlan().Execute(t.Context(), backend)
			if backend.commitCause != nil {
				t.Fatalf("the transaction finished with cause %v", backend.commitCause)
			}
			healthIndex := slices.Index(backend.actions, health)
			if healthIndex < 0 || !slices.Equal(backend.actions[healthIndex:], []string{health, commitOrderTestCommit, cleanupStageName(t)}) {
				t.Fatalf("actions = %q", backend.actions)
			}
			failedCleanup := scenario.failingStage != ""
			if errors.Is(err, errInjectedPlanStep) != failedCleanup || errors.Is(err, errNewInstallationRunsButLeftoverCleanupFailed) != failedCleanup {
				t.Fatalf("cleanup error: %v", err)
			}
			if errors.Is(err, errInjectedUninstallStep) != (scenario.commitFailure != nil) {
				t.Fatalf("commit error: %v", err)
			}
		})
	}
}

func TestCheckHealthReportsTheAppliedConfigurationOnlyWhenHealthy(t *testing.T) {
	t.Parallel()
	for name, healthFailure := range map[string]error{"healthy": nil, "unhealthy": errInjectedPlanStep} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var reported []config.Config
			backend := SystemBackend{
				Health:  func(context.Context) error { return healthFailure },
				Healthy: func(value config.Config) { reported = append(reported, value) },
			}
			plan := testPlan()
			err := backend.CheckHealth(t.Context(), plan)
			if !errors.Is(err, healthFailure) || (healthFailure == nil) != (err == nil) {
				t.Fatalf("error: %v", err)
			}
			if want := map[bool]int{true: 1, false: 0}[healthFailure == nil]; len(reported) != want {
				t.Fatalf("reported %d configurations, want %d", len(reported), want)
			}
		})
	}
}

func TestRetireObsoleteRestoreUnitNamesTheUnitFileWhenSystemdIsUnreachable(t *testing.T) {
	t.Parallel()
	unitFile := filepath.Join(t.TempDir(), obsoleteRestoreUnitName)
	writeRecoveryFixture(t, unitFile, "[Unit]\n", filemode.PrivateFile)
	err := retireObsoleteRestoreUnit(t.Context(), unitFile, func(context.Context) (obsoleteUnitControl, error) {
		return obsoleteUnitControl{}, errInjectedPlanStep
	})
	if !errors.Is(err, errInjectedPlanStep) || !strings.Contains(err.Error(), unitFile) {
		t.Fatalf("error: %v", err)
	}
	assertPathsPresent(t, unitFile)
}
