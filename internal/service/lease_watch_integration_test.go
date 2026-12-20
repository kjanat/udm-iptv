//go:build linux && integration

package service

import (
	"errors"
	"net"
	"path/filepath"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kjanat/udm-iptv/internal/network"
)

// Taking the link down removes its routes and leaves its addresses. The lease
// watch then finds the lease address without the route the hook installed.
func TestLeaseWatchFindsTheLeaseRouteTheKernelLinkLostWhileTheAddressStayed(t *testing.T) {
	enterPrivateRuntime(t)
	uplink := addUpLink(t, "wan-test")
	address := mustAddress(t, "192.0.2.60/24")
	if err := netlink.AddrAdd(uplink, address); err != nil {
		t.Fatal(err)
	}
	route := netlink.Route{
		LinkIndex: uplink.Attrs().Index, Dst: &net.IPNet{IP: net.IPv4(198, 51, 100, 0).To4(), Mask: net.CIDRMask(24, 32)},
		Gw: net.IPv4(192, 0, 2, 1).To4(), Protocol: unix.RTPROT_DHCP, Priority: 1002, Table: unix.RT_TABLE_MAIN, Scope: netlink.SCOPE_UNIVERSE,
	}
	if err := netlink.RouteAdd(&route); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "lease.json")
	lease := network.Lease{Action: "bound", Interface: "wan-test", ManagedAddresses: []netlink.Addr{*address}, ManagedRoutes: []netlink.Route{route}}
	if err := writeLeaseState(path, lease, "run", nil); err != nil {
		t.Fatal(err)
	}
	remaining := leaseAddressesOnTheKernelLink(path, uplink)
	if count, err := remaining(); count != 1 || err != nil {
		t.Fatalf("lease with its address and route: %d, %v", count, err)
	}
	if err := netlink.LinkSetDown(uplink); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(uplink); err != nil {
		t.Fatal(err)
	}
	if count, err := remaining(); count != 0 || !errors.Is(err, errIPTVLeaseRouteLost) {
		t.Fatalf("lease address without its route: %d, %v", count, err)
	}
}
