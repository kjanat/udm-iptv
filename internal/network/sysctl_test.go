package network

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config"
)

func mldConfig(version int) config.Config {
	value := config.Config{Proxy: config.Proxy{MLDVersion: version}}
	value.WAN.Interface = "eth8"
	value.WAN.VLAN = 4
	value.WAN.VLANInterface = "iptv"
	value.LAN.Interfaces = []string{"br0", "br10"}

	return value
}

func TestMLDOffTouchesNoKnob(t *testing.T) {
	baselinePath := filepath.Join(t.TempDir(), "ipv6-sysctl-baseline.json")
	restore, err := EnableIPv6Multicast(mldConfig(0), baselinePath)
	if err != nil {
		t.Fatalf("EnableIPv6Multicast: %v", err)
	}
	if _, err := os.Stat(baselinePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("baseline file with MLD off: %v", err)
	}
	if err := restore(); err != nil {
		t.Fatalf("restore: %v", err)
	}
}

func TestIPv6KnobsCoverTheIPTVLaneAndEveryLAN(t *testing.T) {
	knobs := ipv6Knobs(mldConfig(2))
	want := map[string]string{
		"/proc/sys/net/ipv6/conf/iptv/forwarding": "1",
		"/proc/sys/net/ipv6/conf/iptv/accept_ra":  "2",
		"/proc/sys/net/ipv6/conf/br0/forwarding":  "1",
		"/proc/sys/net/ipv6/conf/br10/forwarding": "1",
	}
	if len(knobs) != len(want) {
		t.Fatalf("got %d knobs, want %d: %v", len(knobs), len(want), knobs)
	}
	for path, value := range want {
		if knobs[path] != value {
			t.Errorf("%s = %q, want %q", path, knobs[path], value)
		}
	}
}

func TestUntaggedIPTVLaneUsesTheWANPort(t *testing.T) {
	value := mldConfig(1)
	value.WAN.VLAN = 0
	knobs := ipv6Knobs(value)
	if _, ok := knobs["/proc/sys/net/ipv6/conf/eth8/accept_ra"]; !ok {
		t.Errorf("untagged IPTV wants accept_ra on the WAN port: %v", knobs)
	}
}

func TestSetSysctlWritesTheWantedValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forwarding")
	seedKnob(t, path, "0")
	if err := setSysctl(path, "1"); err != nil {
		t.Fatalf("setSysctl: %v", err)
	}
	assertKnob(t, path, "1")
}

func seedKnob(t *testing.T, path, value string) {
	t.Helper()
	if err := atomicfile.Write(path, []byte(value+"\n"), 0o600); err != nil {
		t.Fatalf("seed %s: %v", path, err)
	}
}

func assertKnob(t *testing.T, path, want string) {
	t.Helper()
	got, err := readSysctl(path)
	if err != nil {
		t.Fatalf("readSysctl: %v", err)
	}
	if got != want {
		t.Errorf("%s = %q, want %q", path, got, want)
	}
}

func TestRestoreAfterACrashedRunBringsBackTheValueBeforeTheFirstRun(t *testing.T) {
	directory := t.TempDir()
	forwarding := filepath.Join(directory, "forwarding")
	acceptRA := filepath.Join(directory, "accept_ra")
	seedKnob(t, forwarding, "0")
	seedKnob(t, acceptRA, "1")
	knobs := map[string]string{forwarding: "1", acceptRA: acceptRAWhileForwarding}
	baselinePath := filepath.Join(directory, "ipv6-sysctl-baseline.json")

	if _, err := enableKnobsWithPersistedBaseline(knobs, baselinePath); err != nil {
		t.Fatalf("crashed run: %v", err)
	}
	restore, err := enableKnobsWithPersistedBaseline(knobs, baselinePath)
	if err != nil {
		t.Fatalf("run after the crash: %v", err)
	}
	assertKnob(t, forwarding, "1")
	assertKnob(t, acceptRA, acceptRAWhileForwarding)
	if err := restore(); err != nil {
		t.Fatalf("restore: %v", err)
	}
	assertKnob(t, forwarding, "0")
	assertKnob(t, acceptRA, "1")
	if _, err := os.Stat(baselinePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("baseline file after a successful restore: %v", err)
	}
}

func TestBaselineLeftByACrashIsRestoredWhenTheRunChangesNoKnob(t *testing.T) {
	directory := t.TempDir()
	forwarding := filepath.Join(directory, "forwarding")
	seedKnob(t, forwarding, "0")
	baselinePath := filepath.Join(directory, "ipv6-sysctl-baseline.json")
	if _, err := enableKnobsWithPersistedBaseline(map[string]string{forwarding: "1"}, baselinePath); err != nil {
		t.Fatalf("crashed run: %v", err)
	}
	restore, err := enableKnobsWithPersistedBaseline(map[string]string{}, baselinePath)
	if err != nil {
		t.Fatalf("run after the crash: %v", err)
	}
	assertKnob(t, forwarding, "1")
	if err := restore(); err != nil {
		t.Fatalf("restore: %v", err)
	}
	assertKnob(t, forwarding, "0")
	if _, err := os.Stat(baselinePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("baseline file after a successful restore: %v", err)
	}
}

func TestCorruptBaselineStopsTheRunBeforeAnyKnobChanges(t *testing.T) {
	directory := t.TempDir()
	forwarding := filepath.Join(directory, "forwarding")
	seedKnob(t, forwarding, "0")
	baselinePath := filepath.Join(directory, "ipv6-sysctl-baseline.json")
	if err := atomicfile.Write(baselinePath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	restore, err := enableKnobsWithPersistedBaseline(map[string]string{forwarding: "1"}, baselinePath)
	if err == nil {
		t.Fatal("a corrupt baseline file must stop the run")
	}
	if err := restore(); err != nil {
		t.Fatalf("restore after a corrupt baseline: %v", err)
	}
	assertKnob(t, forwarding, "0")
	if _, err := os.Stat(baselinePath); err != nil {
		t.Errorf("the corrupt baseline file must stay for inspection: %v", err)
	}
}

func TestUnreadableBaselineStopsTheRunBeforeAnyKnobChanges(t *testing.T) {
	directory := t.TempDir()
	forwarding := filepath.Join(directory, "forwarding")
	seedKnob(t, forwarding, "0")
	baselinePath := filepath.Join(directory, "ipv6-sysctl-baseline.json")
	if err := os.Mkdir(baselinePath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := enableKnobsWithPersistedBaseline(map[string]string{forwarding: "1"}, baselinePath); err == nil {
		t.Fatal("an unreadable baseline file must stop the run")
	}
	assertKnob(t, forwarding, "0")
}

func TestBaselineWriteFailureStopsTheRunBeforeAnyKnobChanges(t *testing.T) {
	directory := t.TempDir()
	forwarding := filepath.Join(directory, "forwarding")
	seedKnob(t, forwarding, "0")
	dangling := filepath.Join(directory, "dangling")
	if err := os.Symlink(filepath.Join(directory, "absent", "directory"), dangling); err != nil {
		t.Fatal(err)
	}
	baselinePath := filepath.Join(dangling, "ipv6-sysctl-baseline.json")
	restore, err := enableKnobsWithPersistedBaseline(map[string]string{forwarding: "1"}, baselinePath)
	if err == nil {
		t.Fatal("a baseline file write failure must stop the run")
	}
	assertKnob(t, forwarding, "0")
	if err := restore(); err != nil {
		t.Fatalf("restore after a baseline write failure: %v", err)
	}
	assertKnob(t, forwarding, "0")
}

func TestUnreadableKnobStopsTheRunBeforeTheBaselineIsWritten(t *testing.T) {
	directory := t.TempDir()
	baselinePath := filepath.Join(directory, "ipv6-sysctl-baseline.json")
	if _, err := enableKnobsWithPersistedBaseline(map[string]string{filepath.Join(directory, "absent"): "1"}, baselinePath); err == nil {
		t.Fatal("a missing knob must stop the run")
	}
	if _, err := os.Stat(baselinePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("baseline file after an unreadable knob: %v", err)
	}
}

func replaceKnobWithADirectory(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestFailedRestoreLeavesTheBaselineForTheNextRun(t *testing.T) {
	directory := t.TempDir()
	forwarding := filepath.Join(directory, "forwarding")
	seedKnob(t, forwarding, "0")
	baselinePath := filepath.Join(directory, "ipv6-sysctl-baseline.json")
	restore, err := enableKnobsWithPersistedBaseline(map[string]string{forwarding: "1"}, baselinePath)
	if err != nil {
		t.Fatalf("enable: %v", err)
	}
	replaceKnobWithADirectory(t, forwarding)
	if err := restore(); err == nil {
		t.Fatal("a restore that writes no knob must fail")
	}
	baseline, err := loadSysctlBaseline(baselinePath)
	if err != nil {
		t.Fatalf("baseline file after a failed restore: %v", err)
	}
	if baseline[forwarding] != "0" {
		t.Errorf("baseline after a failed restore = %v, want %s at 0", baseline, forwarding)
	}
}

func TestRestoreTreatsTheKnobOfARemovedInterfaceAsRestored(t *testing.T) {
	directory := t.TempDir()
	forwarding := filepath.Join(directory, "forwarding")
	removedInterfaceForwarding := filepath.Join(directory, "removed-interface-forwarding")
	seedKnob(t, forwarding, "0")
	seedKnob(t, removedInterfaceForwarding, "0")
	baselinePath := filepath.Join(directory, "ipv6-sysctl-baseline.json")
	restore, err := enableKnobsWithPersistedBaseline(map[string]string{forwarding: "1", removedInterfaceForwarding: "1"}, baselinePath)
	if err != nil {
		t.Fatalf("enable: %v", err)
	}
	if err := os.Remove(removedInterfaceForwarding); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err != nil {
		t.Fatalf("restore with the knob of a removed interface: %v", err)
	}
	assertKnob(t, forwarding, "0")
	if _, err := os.Stat(baselinePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("baseline file after a successful restore: %v", err)
	}
}

func TestFailedRestoreDropsTheKnobOfARemovedInterfaceFromTheBaseline(t *testing.T) {
	directory := t.TempDir()
	forwarding := filepath.Join(directory, "forwarding")
	removedInterfaceForwarding := filepath.Join(directory, "removed-interface-forwarding")
	seedKnob(t, forwarding, "0")
	seedKnob(t, removedInterfaceForwarding, "0")
	baselinePath := filepath.Join(directory, "ipv6-sysctl-baseline.json")
	restore, err := enableKnobsWithPersistedBaseline(map[string]string{forwarding: "1", removedInterfaceForwarding: "1"}, baselinePath)
	if err != nil {
		t.Fatalf("enable: %v", err)
	}
	replaceKnobWithADirectory(t, forwarding)
	if err := os.Remove(removedInterfaceForwarding); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err == nil {
		t.Fatal("a restore that writes no knob must fail")
	}
	baseline, err := loadSysctlBaseline(baselinePath)
	if err != nil {
		t.Fatalf("baseline file after a failed restore: %v", err)
	}
	if len(baseline) != 1 || baseline[forwarding] != "0" {
		t.Errorf("baseline after a failed restore = %v, want only %s at 0", baseline, forwarding)
	}
}

func TestBaselineSaveFailureAfterAFailedRestoreJoinsBothErrors(t *testing.T) {
	directory := t.TempDir()
	forwarding := filepath.Join(directory, "forwarding")
	seedKnob(t, forwarding, "0")
	baselinePath := filepath.Join(directory, "ipv6-sysctl-baseline.json")
	restore, err := enableKnobsWithPersistedBaseline(map[string]string{forwarding: "1"}, baselinePath)
	if err != nil {
		t.Fatalf("enable: %v", err)
	}
	replaceKnobWithADirectory(t, forwarding)
	if err := os.Remove(baselinePath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(baselinePath, "occupied"), 0o700); err != nil {
		t.Fatal(err)
	}
	err = restore()
	if err == nil || !strings.Contains(err.Error(), "write the IPv6 sysctl baseline file") || !strings.Contains(err.Error(), forwarding) {
		t.Fatalf("restore with an unwritable knob and baseline file: %v", err)
	}
}

func TestBaselineRemovalFailureFailsTheRestore(t *testing.T) {
	directory := t.TempDir()
	forwarding := filepath.Join(directory, "forwarding")
	seedKnob(t, forwarding, "0")
	baselinePath := filepath.Join(directory, "ipv6-sysctl-baseline.json")
	restore, err := enableKnobsWithPersistedBaseline(map[string]string{forwarding: "1"}, baselinePath)
	if err != nil {
		t.Fatalf("enable: %v", err)
	}
	if err := os.Remove(baselinePath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(baselinePath, "occupied"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err == nil {
		t.Fatal("a baseline file that stays must fail the restore")
	}
	assertKnob(t, forwarding, "0")
}

func TestMissingKnobIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent")
	if err := setSysctl(path, "1"); err == nil {
		t.Error("a knob that does not exist must not pass silently")
	}
}

func TestEveryKnobPathSitsUnderTheIPv6Tree(t *testing.T) {
	for path := range ipv6Knobs(mldConfig(2)) {
		if root := filepath.Dir(filepath.Dir(path)); root != sysctlRoot {
			t.Errorf("%s sits under %s, want %s", path, root, sysctlRoot)
		}
	}
}
