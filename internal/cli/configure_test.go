package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/config/configtest"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

var (
	errTestProxyConflict = errors.New("UniFi IGMP Proxy enabled")
	errTestActivation    = errors.New("service failed")
)

func reportNoCompetingMulticastProxy(context.Context) error { return nil }

func TestConfigureSetAppliesFlagsAfterLoading(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "config.json")
	current := configtest.Custom()
	current.WAN.Interface = "eth8"
	if err := config.Save(path, current); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	application := &Application{Version: "test", ConfigPath: path, StateDir: filepath.Join(directory, "state"), Out: &output, Err: &output, proxyPreflight: reportNoCompetingMulticastProxy}
	command := application.root()
	command.SetArgs([]string{"configure", "set", "--wan-interface", "eth9", "--quickleave=true"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	updated, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if updated.WAN.Interface != "eth9" || !updated.Proxy.QuickLeave {
		t.Fatalf("flags were not applied: %#v", updated)
	}
}

func TestConfigureConflictPreservesConfiguration(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "config.json")
	if err := config.Save(path, configtest.KPN()); err != nil {
		t.Fatal(err)
	}
	previous, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	application := &Application{
		ConfigPath: path, StateDir: filepath.Join(directory, "state"), Out: &output, Err: &output,
		proxyPreflight: func(context.Context) error { return errTestProxyConflict },
	}
	command := application.root()
	command.SetArgs([]string{"configure", "set", "--quickleave=true"})
	if err := command.Execute(); !errors.Is(err, errTestProxyConflict) {
		t.Fatalf("configure: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(previous, after) {
		t.Fatalf("configuration changed: %q, %v", after, err)
	}
	if _, err := os.Stat(path + rejectedSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected rejected configuration: %v", err)
	}
	if application.reportConfig != nil || strings.Contains(output.String(), "Configuration saved") {
		t.Fatalf("reported a configuration change: %s", &output)
	}
}

func TestLifecycleConflictDoesNotReachSystemd(t *testing.T) {
	t.Parallel()
	application := &Application{proxyPreflight: func(context.Context) error { return errTestProxyConflict }}
	if err := application.restart(t.Context(), true); !errors.Is(err, errTestProxyConflict) {
		t.Fatalf("restart reached systemd despite conflict: %v", err)
	}
	if err := application.start(t.Context()); !errors.Is(err, errTestProxyConflict) {
		t.Fatalf("start reached systemd despite conflict: %v", err)
	}
}

func TestFailedActivationReportsOnlyCompletedSave(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	application := &Application{Out: &output}
	err := application.finishConfiguration(t.Context(), true, nil, func(context.Context, bool) error { return errTestActivation }, func(context.Context) error {
		t.Fatal("health checked after failed restart")
		return nil
	})
	if !errors.Is(err, errTestActivation) || !strings.Contains(output.String(), "Configuration saved") || strings.Contains(output.String(), "Service restarted") || strings.Contains(output.String(), "Health checks passed") {
		t.Fatalf("error=%v output=%s", err, &output)
	}
}

func seedBR0(value config.Config) config.Config {
	value.WAN.Interface = "eth8"
	value.LAN.Interfaces = []string{"br0"}

	return value
}

// An imported v4 configuration keeps the uplink it names, so only its missing
// interfaces are filled. A fresh console starts from the template seed.
func TestLegacyImportFillsInterfacesWithoutTheTemplateSeed(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	state := filepath.Join(directory, "state")
	v4 := "IPTV_WAN_INTERFACE=\"eth8.35\"\nIPTV_WAN_VLAN=\"4\"\nIPTV_WAN_DHCP=\"true\"\nIPTV_WAN_RANGES=\"213.75.0.0/16\"\n"
	if err := atomicfile.Write(filepath.Join(state, "legacy.conf"), []byte(v4), filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}
	template := func(value config.Config) config.Config {
		value.WAN.Interface = "template"

		return value
	}
	value, fresh, err := loadOrImportConfig(filepath.Join(directory, "config.json"), state, template, seedBR0)
	if err != nil || fresh || value.WAN.Interface != "eth8" || !slices.Equal(value.LAN.Interfaces, []string{"br0"}) {
		t.Fatalf("v4 import = %+v, fresh %v, %v", value.WAN, fresh, err)
	}
	value, fresh, err = loadOrImportConfig(filepath.Join(directory, "config.json"), filepath.Join(directory, "empty"), template, seedBR0)
	if err != nil || !fresh || value.WAN.Interface != "template" {
		t.Fatalf("fresh configuration = %+v, fresh %v, %v", value.WAN, fresh, err)
	}
}

// Switching profile keeps the interfaces a saved configuration holds.
func TestConfigureSetKeepsSavedInterfaces(t *testing.T) {
	t.Parallel()
	for profile, want := range map[string][]string{config.ProfileCustom: {"br20", "br30"}, config.ProfileKPN: {"br20", "br30"}} {
		directory := t.TempDir()
		path := filepath.Join(directory, "config.json")
		current := configtest.KPN()
		current.Profile = config.ProfileCustom
		current.LAN.Interfaces = []string{"br20", "br30"}
		if err := config.Save(path, current); err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		application := &Application{Version: "test", ConfigPath: path, StateDir: filepath.Join(directory, "state"), Out: &output, Err: &output, seed: seedBR0, proxyPreflight: reportNoCompetingMulticastProxy}
		command := application.root()
		command.SetArgs([]string{"configure", "set", "--profile", profile})
		if err := command.Execute(); err != nil {
			t.Fatal(err)
		}
		updated, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(updated.LAN.Interfaces, want) || updated.Profile != profile {
			t.Fatalf("--profile %s saved %s with %v, want %v", profile, updated.Profile, updated.LAN.Interfaces, want)
		}
	}
}

var errProfileSwitchNoticeUnwritable = errors.New("notice output closed")

func saveKPNWithSiteSettingsAndAChosenVLAN(t *testing.T, path string) config.Config {
	t.Helper()
	current := configtest.KPN()
	current.WAN.VLAN = 100
	current.WAN.VLANMAC = "02:00:5e:10:00:01"
	current.WAN.StaticRoutes = []string{"198.51.100.0/24"}
	current.Proxy.QuickLeave, current.Proxy.Debug, current.Proxy.MLDVersion = true, true, config.MaxMLDVersion
	if err := config.Save(path, current); err != nil {
		t.Fatal(err)
	}

	return current
}

func TestConfigureSetProfileKeepsSiteSettingsAndNamesTheReplacedVLAN(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "config.json")
	current := saveKPNWithSiteSettingsAndAChosenVLAN(t, path)
	var output, notices bytes.Buffer
	application := &Application{Version: "test", ConfigPath: path, StateDir: filepath.Join(directory, "state"), Out: &output, Err: &notices, proxyPreflight: reportNoCompetingMulticastProxy}
	command := application.root()
	command.SetArgs([]string{"configure", "set", "--profile", "vivo"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	updated, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if updated.WAN.VLANMAC != current.WAN.VLANMAC || !slices.Equal(updated.WAN.StaticRoutes, current.WAN.StaticRoutes) || updated.Proxy.QuickLeave != current.Proxy.QuickLeave || updated.Proxy.Debug != current.Proxy.Debug || updated.Proxy.MLDVersion != current.Proxy.MLDVersion {
		t.Fatalf("--profile vivo dropped site settings: %+v", updated)
	}
	if want := "Profile vivo changes the VLAN ID from 100 to 20.\n"; notices.String() != want {
		t.Fatalf("notices = %q, want %q", notices.String(), want)
	}
}

func TestConfigureSetProfileStopsWhenTheNoticeCannotBeWritten(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "config.json")
	saveKPNWithSiteSettingsAndAChosenVLAN(t, path)
	previous, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	application := &Application{Version: "test", ConfigPath: path, StateDir: filepath.Join(directory, "state"), Out: &output, Err: failingWriter{failure: errProfileSwitchNoticeUnwritable}}
	command := application.root()
	command.SetArgs([]string{"configure", "set", "--profile", "vivo"})
	if err := command.Execute(); !errors.Is(err, errProfileSwitchNoticeUnwritable) {
		t.Fatalf("configure set = %v, want %v", err, errProfileSwitchNoticeUnwritable)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, previous) {
		t.Fatalf("configuration changed without its notice: %q, %v", after, err)
	}
}

func TestConfigureGetReportsAnUnconfiguredConsole(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	var output bytes.Buffer
	application := &Application{Version: "test", ConfigPath: filepath.Join(directory, "config.json"), StateDir: filepath.Join(directory, "state"), Out: &output, Err: &output}
	for _, args := range [][]string{{"configure", "get"}, {"configure", "get", "profile"}} {
		command := application.root()
		command.SetArgs(args)
		if err := command.Execute(); !errors.Is(err, ErrNotConfigured) {
			t.Fatalf("%v: err = %v", args, err)
		}
	}
	if output.Len() != 0 {
		t.Fatalf("printed a configuration that does not exist: %q", output.String())
	}
}

// A configuration the service will not start with goes back to what ran
// before, and the rejected file stays beside it for inspection.
func TestRollbackConfigurationRestoresThePreviousFile(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "config.json")
	previous := []byte(`{"profile":"kpn"}` + "\n")
	attempted := []byte(`{"profile":"custom"}` + "\n")
	if err := atomicfile.Write(path, attempted, filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}
	rejected, err := rollbackConfiguration(path, previous)
	if err != nil {
		t.Fatal(err)
	}
	if rejected != path+rejectedSuffix {
		t.Fatalf("rejected copy at %s", rejected)
	}
	restored, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(restored, previous) {
		t.Fatalf("restored %q, %v", restored, err)
	}
	kept, err := os.ReadFile(rejected)
	if err != nil || !bytes.Equal(kept, attempted) {
		t.Fatalf("rejected copy %q, %v", kept, err)
	}
	info, err := os.Stat(rejected)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("rejected copy mode %v, %v", info.Mode(), err)
	}
}

func TestRecoveryRestartsAfterCancellationAndOutputFailure(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.json")
	previous := []byte(`{"profile":"kpn"}`)
	if err := atomicfile.Write(path, []byte(`{"profile":"custom"}`), filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	restarted := false
	restart := func(recovery context.Context, check bool) error {
		restarted = true
		assertRecoveredConfiguration(recovery, t, check, path, previous)
		return nil
	}
	reader, writer := io.Pipe()
	_ = reader.Close()
	t.Cleanup(func() {
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
	})
	err := recoverConfiguration(ctx, path, previous, writer, restart)
	if !restarted || !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("restarted=%t, error=%v", restarted, err)
	}
}

func TestConfigurationOutputFailureDoesNotSkipActivation(t *testing.T) {
	t.Parallel()
	reader, writer := io.Pipe()
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
	})
	application := &Application{Out: writer, ConfigPath: filepath.Join(t.TempDir(), "config.json")}
	restarted := false
	err := application.finishConfiguration(t.Context(), true, nil, func(_ context.Context, check bool) error {
		if check {
			t.Fatal("restart must report completion before checking health")
		}
		restarted = true
		return nil
	}, func(context.Context) error {
		return nil
	})
	if !restarted || !application.reportApplied || !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("restart=%t applied=%t error=%v", restarted, application.reportApplied, err)
	}
}

func assertRecoveredConfiguration(recovery context.Context, t *testing.T, check bool, path string, previous []byte) {
	t.Helper()
	if recovery.Err() != nil || !check {
		t.Fatalf("recovery inherited cancellation or skipped health: %v, %t", recovery.Err(), check)
	}
	deadline, ok := recovery.Deadline()
	if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > time.Minute {
		t.Fatalf("recovery deadline: %v, %t", deadline, ok)
	}
	restored, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(restored, previous) {
		t.Fatalf("restart saw %q: %v", restored, err)
	}
}

type configurationFileChangeDuringConfigureSet struct {
	name                        string
	fileBeforeConfigureSet      bool
	changeFileUnderTheLock      func(t *testing.T, path string)
	wantConfigureSetToBeRefused bool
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

func TestConfigureSetRefusesToOverwriteAConfigurationSavedAfterItLoaded(t *testing.T) {
	t.Parallel()
	for _, testCase := range []configurationFileChangeDuringConfigureSet{
		{name: "saved file untouched by another command", fileBeforeConfigureSet: true},
		{name: "fresh console left unconfigured"},
		{name: "saved file changed", fileBeforeConfigureSet: true, changeFileUnderTheLock: saveConcurrentDebugConfiguration, wantConfigureSetToBeRefused: true},
		{name: "file created on a fresh console", changeFileUnderTheLock: saveConcurrentDebugConfiguration, wantConfigureSetToBeRefused: true},
		{name: "saved file deleted", fileBeforeConfigureSet: true, changeFileUnderTheLock: removeConfigurationFile, wantConfigureSetToBeRefused: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			outcome := runConfigureSetAgainstAConcurrentChange(t, testCase)
			if testCase.wantConfigureSetToBeRefused {
				assertConfigureSetWasRefusedAndLeftTheConcurrentChange(t, outcome)
				return
			}
			saved, err := config.Load(outcome.path)
			if outcome.err != nil || err != nil || !saved.Proxy.QuickLeave {
				t.Fatalf("configure set = %v, saved %+v, %v", outcome.err, saved.Proxy, err)
			}
		})
	}
}

type configureSetOutcomeAgainstAConcurrentChange struct {
	application                          *Application
	output                               *bytes.Buffer
	path                                 string
	fileContentsAfterTheConcurrentChange []byte
	err                                  error
}

func runConfigureSetAgainstAConcurrentChange(t *testing.T, testCase configurationFileChangeDuringConfigureSet) configureSetOutcomeAgainstAConcurrentChange {
	t.Helper()
	directory := t.TempDir()
	outcome := configureSetOutcomeAgainstAConcurrentChange{output: &bytes.Buffer{}, path: filepath.Join(directory, "config.json")}
	if testCase.fileBeforeConfigureSet {
		if err := config.Save(outcome.path, configtest.KPN()); err != nil {
			t.Fatal(err)
		}
	}
	outcome.application = &Application{
		Version: "test", ConfigPath: outcome.path, StateDir: filepath.Join(directory, "state"), Out: outcome.output, Err: outcome.output, seed: seedBR0,
		proxyPreflight: func(context.Context) error {
			if testCase.changeFileUnderTheLock != nil {
				testCase.changeFileUnderTheLock(t, outcome.path)
				outcome.fileContentsAfterTheConcurrentChange = readConfigurationFileOrNil(t, outcome.path)
			}
			return nil
		},
	}
	command := outcome.application.root()
	command.SetArgs([]string{"configure", "set", "--quickleave=true"})
	outcome.err = command.Execute()

	return outcome
}

func assertConfigureSetWasRefusedAndLeftTheConcurrentChange(t *testing.T, outcome configureSetOutcomeAgainstAConcurrentChange) {
	t.Helper()
	if !errors.Is(outcome.err, config.ErrConfigurationFileChangedByAnotherCommandSinceThisCommandLoadedIt) {
		t.Fatalf("configure set over a concurrent change = %v", outcome.err)
	}
	if after := readConfigurationFileOrNil(t, outcome.path); !bytes.Equal(after, outcome.fileContentsAfterTheConcurrentChange) {
		t.Fatalf("configure set replaced the concurrent change %q with %q", outcome.fileContentsAfterTheConcurrentChange, after)
	}
	if outcome.application.reportConfig != nil || strings.Contains(outcome.output.String(), "Configuration saved") {
		t.Fatalf("reported a refused configuration change: %s", outcome.output)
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

func TestConfigureSetReportsAnUnreadableConfigurationFileBeforeWriting(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "config.json")
	if err := os.Mkdir(path, filemode.PrivateDir); err != nil {
		t.Fatal(err)
	}
	application := &Application{Version: "test", ConfigPath: path, StateDir: filepath.Join(directory, "state"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}, seed: seedBR0}
	command := application.root()
	command.SetArgs([]string{"configure", "set", "--quickleave=true"})
	err := command.Execute()
	if err == nil || !strings.Contains(err.Error(), "load configuration from "+path) {
		t.Fatalf("configure set over an unreadable configuration file = %v", err)
	}
	if info, statErr := os.Stat(path); statErr != nil || !info.IsDir() {
		t.Fatalf("configure set replaced the unreadable configuration file: %v, %v", info, statErr)
	}
}

func TestConfigureSetReportsAConfigurationFileUnreadableUnderTheLock(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "config.json")
	if err := config.Save(path, configtest.KPN()); err != nil {
		t.Fatal(err)
	}
	application := &Application{
		Version: "test", ConfigPath: path, StateDir: filepath.Join(directory, "state"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{},
		proxyPreflight: func(context.Context) error {
			removeConfigurationFile(t, path)
			return os.Mkdir(path, filemode.PrivateDir)
		},
	}
	command := application.root()
	command.SetArgs([]string{"configure", "set", "--quickleave=true"})
	err := command.Execute()
	if err == nil || !strings.Contains(err.Error(), "check the configuration being replaced") {
		t.Fatalf("configure set over a configuration file unreadable under the lock = %v", err)
	}
	if info, statErr := os.Stat(path); statErr != nil || !info.IsDir() {
		t.Fatalf("configure set replaced the unreadable configuration file: %v, %v", info, statErr)
	}
}

func TestConfigureSetRejectsUnknownProfile(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	application := &Application{Version: "test", ConfigPath: filepath.Join(directory, "config.json"), StateDir: filepath.Join(directory, "state"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}}
	command := application.root()
	command.SetArgs([]string{"configure", "set", "--profile", "missing"})
	err := command.Execute()
	if err == nil || !strings.Contains(err.Error(), "unknown provider profile") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestConfigureSetNeedsAFlag(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	application := &Application{Version: "test", ConfigPath: filepath.Join(directory, "config.json"), StateDir: filepath.Join(directory, "state"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}}
	command := application.root()
	command.SetArgs([]string{"configure", "set"})
	if err := command.Execute(); !errors.Is(err, errNothingToSet) {
		t.Fatalf("err = %v", err)
	}
}

func TestConfigureGetPrintsSettings(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "config.json")
	current := configtest.KPN()
	current.WAN.NATDestinations = []string{"213.75.0.0/16", "217.166.0.0/16"}
	if err := config.Save(path, current); err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct{ args, want string }{
		{"nat-destination", "213.75.0.0/16,217.166.0.0/16\n"},
		{"dhcp", "true\n"},
		{"profile", "kpn\n"},
		{"wan-vlan", "4\n"},
	} {
		var output bytes.Buffer
		application := &Application{Version: "test", ConfigPath: path, StateDir: filepath.Join(directory, "state"), Out: &output, Err: &output}
		command := application.root()
		command.SetArgs([]string{"configure", "get", testCase.args})
		if err := command.Execute(); err != nil {
			t.Fatal(err)
		}
		if output.String() != testCase.want {
			t.Fatalf("get %s = %q, want %q", testCase.args, output.String(), testCase.want)
		}
	}
	var output bytes.Buffer
	application := &Application{Version: "test", ConfigPath: path, StateDir: filepath.Join(directory, "state"), Out: &output, Err: &output}
	command := application.root()
	command.SetArgs([]string{"configure", "get"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var printed config.Config
	if err := json.Unmarshal(output.Bytes(), &printed); err != nil {
		t.Fatal(err)
	}
	if printed.WAN.VLAN != current.WAN.VLAN || printed.Profile != "kpn" {
		t.Fatalf("printed %+v", printed)
	}
	command = application.root()
	command.SetArgs([]string{"configure", "get", "colour"})
	if err := command.Execute(); !errors.Is(err, errUnknownSetting) {
		t.Fatalf("err = %v", err)
	}
}

func TestConfigureRefusesAnUnwritableStateDirectoryBeforeTheForm(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	directory := t.TempDir()
	path := filepath.Join(directory, "config.json")
	if err := config.Save(path, configtest.KPN()); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(directory, "state")
	if err := os.Mkdir(stateDir, 0o500); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	application := &Application{Version: "test", ConfigPath: path, StateDir: stateDir, Out: &output, Err: &output}
	command := application.root()
	command.SetArgs([]string{"reconfigure"})
	err := command.Execute()
	if !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), "prepare the configuration change") {
		t.Fatalf("reconfigure with an unwritable state directory: %v", err)
	}
	if strings.Contains(output.String(), "?") {
		t.Fatalf("the form was opened:\n%s", output.String())
	}
}
