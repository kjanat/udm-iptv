package installer

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
)

const packageDebconfStub = `db_get() {
	case "$1" in
		udm-iptv/profile) RET=$TEST_PROFILE ;;
		*) return 1 ;;
	esac
}
db_unregister() { printf 'unregister %s\n' "$1" >> "$TEST_CALLS"; }
db_stop() { :; }
db_version() { :; }
db_capb() { :; }
db_input() { printf '%s\n' "$*" >> "$TEST_CALLS"; }
db_go() { :; }
`

const packageBinaryStub = `#!/bin/sh
printf '%s\n' "$*" >> "$TEST_CALLS"
if [ "$1 $2" = "configure get" ] && [ "$TEST_STATE" = fresh ]; then
	exit 3
fi
if [ "$1 $2" = "configure get" ] && [ "$TEST_STATE" = rejected ]; then
	echo "validate config.json: WAN interface must be a valid Linux interface name" >&2
	exit 1
fi
`

const packageLegacyDebconfPurge = `unregister udm-iptv/wan-port
unregister udm-iptv/profile-note
unregister udm-iptv/wan-interface
unregister udm-iptv/wan-vlan-separate
unregister udm-iptv/wan-vlan
unregister udm-iptv/wan-vlan-interface
unregister udm-iptv/wan-vlan-mac
unregister udm-iptv/wan-ranges
unregister udm-iptv/wan-ranges-gw-dest
unregister udm-iptv/wan-dhcp
unregister udm-iptv/wan-dhcp-options
unregister udm-iptv/wan-static-ip
unregister udm-iptv/lan-interfaces
unregister udm-iptv/igmpproxy-program
unregister udm-iptv/igmpproxy-quickleave
unregister udm-iptv/igmpproxy-debug
unregister udm-iptv/igmpproxy-igmp-version
`

func TestPackagePostinstallPurgesLegacyDebconfQuestionsAndKeepsProfile(t *testing.T) {
	t.Parallel()
	calls := runPackageScript(t, "postinstall", "legacy", "kpn")
	if !strings.HasPrefix(calls, packageLegacyDebconfPurge) || strings.Contains(calls, "unregister udm-iptv/profile\n") {
		t.Fatalf("calls = %q", calls)
	}
}

func runPackageScript(t *testing.T, scriptName, state, profile string) string {
	t.Helper()
	command, directory := packageScriptCommand(t, scriptName, state, profile)
	if output, runErr := command.CombinedOutput(); runErr != nil {
		t.Fatalf("%s: %v\n%s", scriptName, runErr, output)
	}
	calls, err := os.ReadFile(filepath.Join(directory, "calls"))
	if err != nil {
		t.Fatal(err)
	}

	return string(calls)
}

func packageScriptCommand(t *testing.T, scriptName, state, profile string) (*exec.Cmd, string) {
	t.Helper()
	directory := t.TempDir()
	if err := os.MkdirAll(filepath.Join(directory, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{"confmodule": packageDebconfStub, "bin/udm-iptv": packageBinaryStub} {
		if err := atomicfile.Write(filepath.Join(directory, name), []byte(contents), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if state == "saved" {
		if err := atomicfile.Write(filepath.Join(directory, "config.json"), []byte("saved choice"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "packaging", "deb", scriptName))
	if err != nil {
		t.Fatal(err)
	}
	script := strings.NewReplacer(
		"/data/udm-iptv", directory,
		"/usr/share/debconf/confmodule", filepath.Join(directory, "confmodule"),
		"/usr/local/bin/udm-iptv", filepath.Join(directory, "command"),
	).Replace(string(data))
	installPackageScriptSyncStub(t, directory)
	command := exec.CommandContext(t.Context(), "sh", "-ec", script)
	command.Env = append(os.Environ(),
		"TEST_STATE="+state, "TEST_PROFILE="+profile,
		"TEST_CALLS="+filepath.Join(directory, "calls"))
	command.Env = append(command.Env, packageScriptSyncStubEnvironment(directory, packageScriptSyncSucceeds)...)

	return command, directory
}

func TestPackagePreservesTelemetryDefaultsAndChoices(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ state, profile, want string }{
		{"fresh", "kpn", "configure get\nconfigure set --profile kpn\ninstall --force --non-interactive\n"},
		{"legacy", "kpn", "configure get\ninstall --force --non-interactive\n"},
		{"saved", "kpn", "configure get\ninstall --force --non-interactive\n"},
		{"fresh", "custom", "configure get\n"},
	} {
		t.Run(test.state+test.profile, func(t *testing.T) {
			calls, purged := strings.CutPrefix(runPackageScript(t, "postinstall", test.state, test.profile), packageLegacyDebconfPurge)
			if !purged || calls != test.want {
				t.Fatalf("calls = %q; want %q", calls, test.want)
			}
		})
	}
}

func TestPackageAsksForProfile(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"fresh", "legacy", "saved"} {
		calls := runPackageScript(t, "config", state, "kpn")
		if calls != "high udm-iptv/profile\n" {
			t.Fatalf("state %s: prompt calls = %q", state, calls)
		}
	}
}
