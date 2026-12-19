//go:build linux && integration

package network

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/vishvananda/netlink"
)

func readKnobsDifferentFromTheWantedValues(t *testing.T, knobs map[string]string) map[string]string {
	t.Helper()
	values := map[string]string{}
	for path, want := range knobs {
		value, err := readSysctl(path)
		if err != nil {
			t.Fatal(err)
		}
		if value == want {
			t.Fatalf("%s already holds %q before the first run", path, value)
		}
		values[path] = value
	}

	return values
}

func assertKnobs(t *testing.T, knobs map[string]string) {
	t.Helper()
	for path, want := range knobs {
		assertKnob(t, path, want)
	}
}

func TestKernelIPv6KnobsReturnToTheirValuesBeforeACrashedRun(t *testing.T) {
	enterPrivateNamespace(t)
	if err := netlink.LinkAdd(&netlink.Veth{Name: "iptv-sysctl", PeerName: "lan-sysctl"}); err != nil {
		t.Fatal(err)
	}
	value := mldConfig(2)
	value.WAN.Interface = "iptv-sysctl"
	value.WAN.VLAN = 0
	value.LAN.Interfaces = []string{"lan-sysctl"}
	knobs := ipv6Knobs(value)
	before := readKnobsDifferentFromTheWantedValues(t, knobs)
	baselinePath := filepath.Join(t.TempDir(), "ipv6-sysctl-baseline.json")

	if _, err := EnableIPv6Multicast(value, baselinePath); err != nil {
		t.Fatalf("crashed run: %v", err)
	}
	restore, err := EnableIPv6Multicast(value, baselinePath)
	if err != nil {
		t.Fatalf("run after the crash: %v", err)
	}
	assertKnobs(t, knobs)
	if err := restore(); err != nil {
		t.Fatalf("restore: %v", err)
	}
	assertKnobs(t, before)
	if _, err := os.Stat(baselinePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("baseline file after a successful restore: %v", err)
	}
}

func TestKernelRestoreSucceedsAfterALANInterfaceIsRemoved(t *testing.T) {
	enterPrivateNamespace(t)
	for _, name := range []string{"iptv-sysctl", "lan-sysctl"} {
		if err := netlink.LinkAdd(&netlink.Veth{Name: name, PeerName: name + "-p"}); err != nil {
			t.Fatal(err)
		}
	}
	value := mldConfig(2)
	value.WAN.Interface = "iptv-sysctl"
	value.WAN.VLAN = 0
	value.LAN.Interfaces = []string{"lan-sysctl"}
	iptvKnobs := ipv6Knobs(value)
	delete(iptvKnobs, filepath.Join(sysctlRoot, "lan-sysctl", "forwarding"))
	before := readKnobsDifferentFromTheWantedValues(t, iptvKnobs)
	baselinePath := filepath.Join(t.TempDir(), "ipv6-sysctl-baseline.json")
	restore, err := EnableIPv6Multicast(value, baselinePath)
	if err != nil {
		t.Fatalf("enable: %v", err)
	}
	lan, err := netlink.LinkByName("lan-sysctl")
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkDel(lan); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err != nil {
		t.Fatalf("restore after the LAN interface was removed: %v", err)
	}
	assertKnobs(t, before)
	if _, err := os.Stat(baselinePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("baseline file after a successful restore: %v", err)
	}
}
