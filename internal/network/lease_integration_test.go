//go:build linux && integration

package network

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kjanat/udm-iptv/internal/config"
)

// CI runs this test with privileges; all changes live in a private network
// namespace, never in the runner's or router's network namespace.
func TestKernelLeaseRenewal(t *testing.T) {
	enterPrivateNamespace(t)
	if err := netlink.LinkAdd(&netlink.Dummy{Name: "iptv-test"}); err != nil {
		t.Fatal(err)
	}
	link, err := netlink.LinkByName("iptv-test")
	if err != nil {
		t.Fatal(err)
	}
	// The dummy carries no alias, so this is the borrowed-link path: the hook
	// hands over the previous lease and only its address may be retired.
	lease := testLease()
	lease.Interface = link.Attrs().Name
	lease.Action = "bound"
	previous := Lease{}
	apply := func() {
		t.Helper()
		mustApplyLease(t, &lease, previous)
		previous = lease
	}
	apply()
	checkLease(t, link, lease.Address, 1)
	lease.Action = "renew"
	for range 3 {
		apply()
		checkLease(t, link, lease.Address, 1)
	}
	invalid := lease
	invalid.StaticRoutes = []string{"198.51.100.0/24", "192.0.2.1", "invalid"}
	if err := ApplyLease(&invalid, previous, LeaseRouting{Policy: config.RoutesAllowDefault}); err == nil {
		t.Fatal("invalid option accepted")
	}
	checkLease(t, link, lease.Address, 1)
	// Same subnet, different host: Linux may remove a secondary address when
	// the old primary address is deleted. The new address must survive cleanup.
	lease.Address = "192.0.2.3"
	apply()
	checkLease(t, link, lease.Address, 1)
	lease.StaticRoutes = []string{"198.51.100.0/24", "192.0.2.1"}
	apply()
	checkLease(t, link, lease.Address, 1)
	lease.Address, lease.Mask = "198.51.100.2", "32"
	apply()
	checkLease(t, link, lease.Address, 2)
	lease.Action = "deconfig"
	apply()
	checkCleared(t, link)
}

func checkCleared(t *testing.T, link netlink.Link) {
	t.Helper()
	addresses, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil || len(addresses) != 0 {
		t.Fatalf("deconfig addresses: %v, %v", addresses, err)
	}
	routes, err := netlink.RouteList(link, netlink.FAMILY_V4)
	if err != nil || len(routes) != 0 {
		t.Fatalf("deconfig routes: %v, %v", routes, err)
	}
}

func enterPrivateNamespace(t *testing.T) {
	t.Helper()
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
	original, err := os.Open(fmt.Sprintf("/proc/self/task/%d/ns/net", unix.Gettid()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		err := original.Close()
		if err != nil {
			t.Error(err)
		}
	})
	if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		err := unix.Setns(int(original.Fd()), unix.CLONE_NEWNET)
		if err != nil {
			// Do not let Go reuse a thread still attached to the test namespace.
			panic(err)
		}
	})
}

func mustApplyLease(t *testing.T, lease *Lease, previous Lease) {
	t.Helper()
	if err := ApplyLease(lease, previous, LeaseRouting{Policy: config.RoutesAllowDefault}); err != nil {
		t.Fatal(err)
	}
}

func checkLease(t *testing.T, link netlink.Link, address string, wantRoutes int) {
	t.Helper()
	addresses, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		t.Fatal(err)
	}
	if len(addresses) != 1 || addresses[0].IP.String() != address {
		t.Fatalf("unexpected lease addresses: %v", addresses)
	}
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{LinkIndex: link.Attrs().Index, Protocol: routeProtocolDHCP}, netlink.RT_FILTER_OIF|netlink.RT_FILTER_PROTOCOL)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != wantRoutes {
		t.Fatalf("unexpected DHCP routes: %v", routes)
	}
}

func TestKernelBorrowedLeasePreservesForeignDHCPRoute(t *testing.T) {
	enterPrivateNamespace(t)
	link := kernelDummy(t, "iptv-test")
	firmwareAddress := uplinkAddress()
	if err := netlink.AddrAdd(link, &firmwareAddress); err != nil {
		t.Fatal(err)
	}
	foreign, err := dhcpRoute(link.Attrs().Index, "203.0.113.0/24", "0.0.0.0", 700)
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.RouteAdd(&foreign); err != nil {
		t.Fatal(err)
	}
	if err := ResetLease(link); err != nil {
		t.Fatal(err)
	}
	lease := testLease()
	lease.Interface = link.Attrs().Name
	mustApplyLease(t, &lease, Lease{})
	deconfig := Lease{Action: "deconfig", Interface: lease.Interface}
	mustApplyLease(t, &deconfig, lease)
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{LinkIndex: link.Attrs().Index, Protocol: routeProtocolDHCP}, netlink.RT_FILTER_OIF|netlink.RT_FILTER_PROTOCOL)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 1 || !trackedRoute(routes[0], []netlink.Route{foreign}) {
		t.Fatalf("foreign DHCP route changed: %v", routes)
	}
}

func TestKernelBorrowedLeaseRenewsAndClearsItsRoutesWithoutCarrier(t *testing.T) {
	enterPrivateNamespace(t)
	if err := netlink.LinkAdd(&netlink.Veth{Name: "iptv-nc", PeerName: "iptv-nc-peer"}); err != nil {
		t.Fatal(err)
	}
	link := kernelLink(t, "iptv-nc")
	lease := testLease()
	lease.Interface = link.Attrs().Name
	lease.Action = "bound"
	mustApplyLease(t, &lease, Lease{})
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{LinkIndex: link.Attrs().Index, Protocol: routeProtocolDHCP}, netlink.RT_FILTER_OIF|netlink.RT_FILTER_PROTOCOL)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) == 0 || !slices.ContainsFunc(routes, func(route netlink.Route) bool { return route.Flags&unix.RTNH_F_LINKDOWN != 0 }) {
		t.Fatalf("the kernel reported the DHCP routes of a link without carrier without RTNH_F_LINKDOWN: %+v", routes)
	}
	renewed := testLease()
	renewed.Interface = lease.Interface
	if err := ApplyLease(&renewed, lease, LeaseRouting{Policy: config.RoutesAllowDefault}); err != nil {
		t.Fatalf("renewal without carrier refused the routes of the previous lease: %v", err)
	}
	checkLease(t, link, renewed.Address, 1)
	deconfig := Lease{Action: "deconfig", Interface: lease.Interface}
	mustApplyLease(t, &deconfig, renewed)
	checkCleared(t, link)
}

func TestKernelVLANRequiresOwnership(t *testing.T) {
	enterPrivateNamespace(t)
	parent := kernelDummy(t, "parent-test")
	value := config.DefaultKPN()
	value.WAN.Interface = "parent-test"
	value.WAN.VLANInterface = "iptv-test"
	value.WAN.VLAN = 4
	foreign := &netlink.Vlan{Name: "iptv-test", ParentIndex: parent.Attrs().Index, VlanId: 4}
	if err := netlink.LinkAdd(foreign); err != nil {
		t.Fatal(err)
	}
	before := kernelLink(t, "iptv-test")
	vlanCreationIntentPath := filepath.Join(t.TempDir(), "vlan-creation-intent.json")
	if _, err := ensureVLAN(value, parent, vlanCreationIntentPath); !errors.Is(err, errForeignVLAN) {
		t.Fatalf("foreign matching VLAN accepted: %v", err)
	}
	after := kernelLink(t, "iptv-test")
	if after.Attrs().Index != before.Attrs().Index || after.Attrs().Alias != "" {
		t.Fatalf("foreign VLAN mutated: %v", after)
	}
	if err := netlink.LinkSetAlias(after, linkAlias); err != nil {
		t.Fatal(err)
	}
	replaced, err := ensureVLAN(value, parent, vlanCreationIntentPath)
	if err != nil {
		t.Fatal(err)
	}
	if replaced.Attrs().Index == before.Attrs().Index {
		t.Fatal("marked VLAN not replaced")
	}
	persisted, err := netlink.LinkByName("iptv-test")
	if err != nil || !owned(persisted) {
		t.Fatalf("replacement ownership missing: %v, %v", persisted, err)
	}
}

func TestKernelVLANCreationIntentReplacesTheUnmarkedVLANOfADeadRun(t *testing.T) {
	enterPrivateNamespace(t)
	parent := kernelDummy(t, "parent-test")
	value := config.DefaultKPN()
	value.WAN.Interface = "parent-test"
	value.WAN.VLANInterface = "iptv-test"
	value.WAN.VLAN = 4
	leftover := &netlink.Vlan{Name: "iptv-test", ParentIndex: parent.Attrs().Index, VlanId: 4}
	if err := netlink.LinkAdd(leftover); err != nil {
		t.Fatal(err)
	}
	vlanCreationIntentPath := filepath.Join(t.TempDir(), "vlan-creation-intent.json")
	writeVLANCreationIntent(t, vlanCreationIntentPath, vlanCreationIntent{Name: "iptv-test", ParentIndex: parent.Attrs().Index, VLANID: 4, LinkIndex: leftover.Index + 1})
	if _, err := ensureVLAN(value, parent, vlanCreationIntentPath); !errors.Is(err, errForeignVLAN) {
		t.Fatalf("an intent naming another interface index adopted the unmarked VLAN: %v", err)
	}
	writeVLANCreationIntent(t, vlanCreationIntentPath, vlanCreationIntent{Name: "iptv-test", ParentIndex: parent.Attrs().Index, VLANID: 4, LinkIndex: leftover.Index})

	replacement, err := ensureVLAN(value, parent, vlanCreationIntentPath)
	if err != nil {
		t.Fatalf("the intent of the dead run did not release its unmarked VLAN: %v", err)
	}
	if replacement.Attrs().Index == leftover.Index || !owned(replacement) {
		t.Fatalf("ensureVLAN returned %+v, want a marked replacement of index %d", replacement.Attrs(), leftover.Index)
	}
	assertVLANCreationIntentAbsent(t, vlanCreationIntentPath)
}

func TestKernelBorrowedFinalAddressPreservesForeignRoute(t *testing.T) {
	enterPrivateNamespace(t)
	link := kernelDummy(t, "iptv-test")
	lease := testLease()
	lease.Interface = link.Attrs().Name
	mustApplyLease(t, &lease, Lease{})
	foreign, err := dhcpRoute(link.Attrs().Index, "203.0.113.0/24", "0.0.0.0", 700)
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.RouteAdd(&foreign); err != nil {
		t.Fatal(err)
	}
	deconfig := Lease{Action: "deconfig", Interface: lease.Interface}
	if err := ApplyLease(&deconfig, lease, LeaseRouting{Policy: config.RoutesAllowDefault}); !errors.Is(err, errBorrowedAddressInUse) {
		t.Fatalf("unsafe final address cleanup accepted: %v", err)
	}
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{LinkIndex: link.Attrs().Index, Protocol: routeProtocolDHCP}, netlink.RT_FILTER_OIF|netlink.RT_FILTER_PROTOCOL)
	if err != nil || len(routes) != 1 || !trackedRoute(routes[0], []netlink.Route{foreign}) {
		t.Fatalf("foreign route lost: %v / %v", routes, err)
	}
	if err := netlink.RouteDel(&foreign); err != nil {
		t.Fatal(err)
	}
	mustApplyLease(t, &deconfig, lease)
	checkCleared(t, link)
}

func TestKernelResetLeaseClearsSecondaryAddressesRemovedWithTheirPrimary(t *testing.T) {
	enterPrivateNamespace(t)
	if err := netlink.LinkAdd(&netlink.Veth{Name: "iptv-reset", PeerName: "iptv-reset-p"}); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetAlias(kernelLink(t, "iptv-reset"), linkAlias); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/proc/sys/net/ipv4/conf/all/promote_secondaries", "/proc/sys/net/ipv4/conf/iptv-reset/promote_secondaries"} {
		if err := writeSysctl(path, "0"); err != nil {
			t.Fatal(err)
		}
	}
	link := kernelLink(t, "iptv-reset")
	for _, raw := range []string{"192.0.2.2/24", "192.0.2.3/24"} {
		address, err := netlink.ParseAddr(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := netlink.AddrAdd(link, address); err != nil {
			t.Fatal(err)
		}
	}
	if err := ResetLease(link); err != nil {
		t.Fatalf("reset after the kernel removed the secondary address with its primary: %v", err)
	}
	checkCleared(t, link)
}

func TestKernelReportsAlreadyAbsentRoutesAndAddressesToTheAbsenceClassifier(t *testing.T) {
	enterPrivateNamespace(t)
	if err := netlink.LinkAdd(&netlink.Veth{Name: "iptv-absent", PeerName: "iptv-absent-p"}); err != nil {
		t.Fatal(err)
	}
	link := kernelLink(t, "iptv-absent")
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatal(err)
	}
	route, err := dhcpRoute(link.Attrs().Index, "198.51.100.0/24", "0.0.0.0", 700)
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.RouteDel(&route); !netlinkDeletionTargetWasAlreadyAbsent(err) {
		t.Fatalf("delete of an absent route: %v", err)
	}
	if err := systemOperations().deleteRouteUnlessAlreadyAbsent(&route); err != nil {
		t.Fatalf("delete of an absent route through the operations: %v", err)
	}
	address := uplinkAddress()
	if err := netlink.AddrDel(link, &address); !netlinkDeletionTargetWasAlreadyAbsent(err) {
		t.Fatalf("delete of an absent address: %v", err)
	}
	removedByThisCall, err := systemOperations().deleteAddressUnlessAlreadyAbsent(link, &address)
	if err != nil || removedByThisCall {
		t.Fatalf("delete of an absent address through the operations: removed %t, %v", removedByThisCall, err)
	}
}

func kernelDummy(t *testing.T, name string) netlink.Link {
	t.Helper()
	if err := netlink.LinkAdd(&netlink.Dummy{Name: name}); err != nil {
		t.Fatal(err)
	}
	link := kernelLink(t, name)
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatal(err)
	}
	return link
}

func kernelLink(t *testing.T, name string) netlink.Link {
	t.Helper()
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatal(err)
	}
	return link
}
