package installer

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/config/configtest"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

type configurationFileChangeBeforeSaveConfig struct {
	name                       string
	fileBeforeInstallLoadedIt  bool
	changeFileBeforeSaveConfig func(t *testing.T, path string)
	wantSaveConfigToBeRefused  bool
}

func saveConcurrentDebugConfiguration(t *testing.T, path string) {
	t.Helper()
	concurrent := configtest.KPN()
	concurrent.Proxy.Debug = true
	if err := config.Save(path, concurrent); err != nil {
		t.Fatal(err)
	}
}

func removeConfigurationFile(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

func TestSaveConfigRefusesToOverwriteAConfigurationSavedAfterInstallLoadedIt(t *testing.T) {
	t.Parallel()
	for _, testCase := range []configurationFileChangeBeforeSaveConfig{
		{name: "saved file untouched by another command", fileBeforeInstallLoadedIt: true},
		{name: "fresh console left unconfigured"},
		{name: "saved file changed", fileBeforeInstallLoadedIt: true, changeFileBeforeSaveConfig: saveConcurrentDebugConfiguration, wantSaveConfigToBeRefused: true},
		{name: "file created on a fresh console", changeFileBeforeSaveConfig: saveConcurrentDebugConfiguration, wantSaveConfigToBeRefused: true},
		{name: "saved file deleted", fileBeforeInstallLoadedIt: true, changeFileBeforeSaveConfig: removeConfigurationFile, wantSaveConfigToBeRefused: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			runSaveConfigAgainstAConcurrentChange(t, testCase)
		})
	}
}

func runSaveConfigAgainstAConcurrentChange(t *testing.T, testCase configurationFileChangeBeforeSaveConfig) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if testCase.fileBeforeInstallLoadedIt {
		if err := config.Save(path, configtest.Custom()); err != nil {
			t.Fatal(err)
		}
	}
	configurationFileBeforeInstallLoadedIt, err := config.ReadConfigurationFileSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if testCase.changeFileBeforeSaveConfig != nil {
		testCase.changeFileBeforeSaveConfig(t, path)
	}
	fileContentsBeforeSaveConfig := readConfigurationFileOrNil(t, path)
	var saved []config.Config
	backend := SystemBackend{Saved: func(value config.Config) { saved = append(saved, value) }}
	plan := Plan{Config: configtest.KPN(), ConfigPath: path, ConfigurationFileBeforeInstallLoadedIt: configurationFileBeforeInstallLoadedIt}
	err = backend.SaveConfig(t.Context(), plan)
	if !testCase.wantSaveConfigToBeRefused {
		assertSaveConfigWroteThePlannedConfiguration(t, path, err, saved)
		return
	}
	if !errors.Is(err, config.ErrConfigurationFileChangedByAnotherCommandSinceThisCommandLoadedIt) {
		t.Fatalf("SaveConfig over a concurrent change = %v", err)
	}
	if len(saved) != 0 {
		t.Fatalf("SaveConfig reported a refused configuration as saved: %+v", saved)
	}
	if after := readConfigurationFileOrNil(t, path); !bytes.Equal(after, fileContentsBeforeSaveConfig) {
		t.Fatalf("SaveConfig replaced the concurrent change %q with %q", fileContentsBeforeSaveConfig, after)
	}
}

func assertSaveConfigWroteThePlannedConfiguration(t *testing.T, path string, err error, saved []config.Config) {
	t.Helper()
	if err != nil || len(saved) != 1 {
		t.Fatalf("SaveConfig = %v, reported %d saves", err, len(saved))
	}
	written, err := config.Load(path)
	if err != nil || written.Profile != config.ProfileKPN {
		t.Fatalf("SaveConfig wrote profile %q, %v", written.Profile, err)
	}
}

func TestSaveConfigReportsAConfigurationFileUnreadableUnderTheLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.Mkdir(path, filemode.PrivateDir); err != nil {
		t.Fatal(err)
	}
	var saved []config.Config
	backend := SystemBackend{Saved: func(value config.Config) { saved = append(saved, value) }}
	err := backend.SaveConfig(t.Context(), Plan{Config: configtest.KPN(), ConfigPath: path})
	if err == nil || !strings.Contains(err.Error(), "check the configuration being replaced") {
		t.Fatalf("SaveConfig over an unreadable configuration file = %v", err)
	}
	if info, statErr := os.Stat(path); statErr != nil || !info.IsDir() || len(saved) != 0 {
		t.Fatalf("SaveConfig replaced the unreadable configuration file: %v, %v, reported %d saves", info, statErr, len(saved))
	}
}

func readConfigurationFileOrNil(t *testing.T, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return contents
}

func TestSystemdUnitWaitsForNativeReadiness(t *testing.T) {
	t.Parallel()
	unit := systemdUnit("/custom state/bin/udm-iptv", "/custom state/config.json", "/custom state")
	for _, expected := range []string{
		"Type=notify", "NotifyAccess=main", "TimeoutStartSec=45s", "KillMode=mixed",
		`Environment="UDM_IPTV_STATE_DIR=/custom state"`,
		`ExecStart="/custom state/bin/udm-iptv" daemon --config "/custom state/config.json"`,
	} {
		if !strings.Contains(unit, expected) {
			t.Errorf("unit does not contain %q:\n%s", expected, unit)
		}
	}
}
