package network

import (
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kjanat/udm-iptv/internal/config"
)

var (
	errInjectedFailure = errors.New("injected failure")
	errInjectedNetlink = errors.New("injected netlink failure")
)

func TestLeaseFailuresKeepOperationAndCause(t *testing.T) {
	want := errInjectedFailure
	for _, stage := range []string{"find DHCP interface", "apply DHCP address", "bring DHCP interface up", "apply DHCP routes", "retire previous DHCP address"} {
		t.Run(stage, func(t *testing.T) {
			fixture := &leaseFixture{}
			ops := fixture.ops()
			switch stage {
			case "find DHCP interface":
				ops.link = func(string) (netlink.Link, error) { return nil, want }
			case "apply DHCP address":
				ops.replaceAddress = func(netlink.Link, *netlink.Addr) error { return want }
			case "bring DHCP interface up":
				ops.up = func(netlink.Link) error { return want }
			case "apply DHCP routes":
				ops.replaceRoute = func(*netlink.Route) error { return want }
			case "retire previous DHCP address":
				ops.addresses = func(netlink.Link, int) ([]netlink.Addr, error) { return nil, want }
			}
			err := applyLease(testLease(), ops)
			if !errors.Is(err, want) || !strings.Contains(err.Error(), stage) {
				t.Fatalf("missing cause or operation: %v", err)
			}
		})
	}
}

type leaseFixture struct {
	routes        []netlink.Route
	addresses     []netlink.Addr
	changes       []string
	failReplace   bool
	dropSecondary bool
}

func ownedLink() netlink.Link {
	return &netlink.Dummy{Index: 52, Alias: linkAlias}
}

func borrowedLink() netlink.Link {
	return &netlink.Dummy{Index: 52, Name: "eth8"}
}

func (f *leaseFixture) ops() leaseOperations {
	return leaseOperations{
		link:           func(string) (netlink.Link, error) { return ownedLink(), nil },
		addresses:      func(netlink.Link, int) ([]netlink.Addr, error) { return f.addresses, nil },
		replaceAddress: f.replaceAddress,
		deleteAddress:  f.deleteAddress,
		up:             f.up,
		routes:         f.listRoutes,
		replaceRoute:   f.replaceRoute,
		addRoute:       f.addRoute,
		deleteRoute:    f.deleteRoute,
	}
}

func (f *leaseFixture) replaceAddress(_ netlink.Link, a *netlink.Addr) error {
	f.changes = append(f.changes, "address")
	for _, old := range f.addresses {
		if sameAddress(old, *a) {
			return nil
		}
	}
	f.addresses = append(f.addresses, *a)

	return nil
}

func (f *leaseFixture) deleteAddress(_ netlink.Link, a *netlink.Addr) error {
	f.changes = append(f.changes, "delete-address")
	if f.dropSecondary {
		f.addresses = nil
		f.routes = nil

		return nil
	}
	for i, old := range f.addresses {
		if sameAddress(old, *a) {
			f.addresses = append(f.addresses[:i:i], f.addresses[i+1:]...)

			break
		}
	}

	return nil
}

func (f *leaseFixture) up(netlink.Link) error {
	f.changes = append(f.changes, "up")

	return nil
}

func (f *leaseFixture) listRoutes(int, *netlink.Route, uint64) ([]netlink.Route, error) {
	return append([]netlink.Route(nil), f.routes...), nil
}

func (f *leaseFixture) replaceRoute(r *netlink.Route) error {
	f.changes = append(f.changes, "replace-route")
	if f.failReplace {
		return errInjectedNetlink
	}
	for i, old := range f.routes {
		if leaseRouteKey(old) == leaseRouteKey(*r) {
			f.routes[i] = *r

			return nil
		}
	}
	f.routes = append(f.routes, *r)

	return nil
}

func (f *leaseFixture) deleteRoute(r *netlink.Route) error {
	f.changes = append(f.changes, "delete-route")
	for i, old := range f.routes {
		if leaseRouteKey(old) == leaseRouteKey(*r) {
			f.routes = append(f.routes[:i:i], f.routes[i+1:]...)

			break
		}
	}

	return nil
}

func testLease() Lease {
	return Lease{Action: "renew", Interface: "iptv", Address: "192.0.2.2", Mask: "24", StaticRoutes: []string{"213.75.112.0/21", "192.0.2.1"}}
}

func TestInvalidLeaseDoesNotMutateNetwork(t *testing.T) {
	t.Parallel()
	for _, change := range []func(*Lease){
		func(l *Lease) { l.StaticRoutes = append(l.StaticRoutes, "bad") },
		func(l *Lease) { l.StaticRoutes = append(l.StaticRoutes, "invalid", "192.0.2.1") },
		func(l *Lease) { l.StaticRoutes[1] = "invalid" },
		func(l *Lease) { l.StaticRoutes[0] = "2001:db8::/32" },
		func(l *Lease) { l.StaticRoutes[1] = "2001:db8::1" },
		func(l *Lease) { l.Address = "2001:db8::1" },
		func(l *Lease) { l.Broadcast = "invalid" },
		func(l *Lease) { l.Mask = "255.0.255.0" },
		func(l *Lease) { l.Metric = -1 },
	} {
		lease := testLease()
		change(&lease)
		fixture := &leaseFixture{}
		err := applyLease(lease, fixture.ops())
		if err == nil {
			t.Errorf("invalid lease accepted: %+v", lease)
		}
		if len(fixture.changes) != 0 {
			t.Fatalf("invalid lease changed network: %v", fixture.changes)
		}
	}
}

func TestUnchangedRenewalDoesNotReplaceOrDeleteRoutes(t *testing.T) {
	t.Parallel()
	fixture := &leaseFixture{}
	lease := testLease()
	err := applyLease(lease, fixture.ops())
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		fixture.changes = nil
		err := applyLease(lease, fixture.ops())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(fixture.changes, []string{"address", "up"}) {
			t.Fatalf("renew changed routes: %v", fixture.changes)
		}
		if len(fixture.routes) != 1 {
			t.Fatalf("duplicate routes: %v", fixture.routes)
		}
	}
}

func TestChangedLeaseAppliesBeforeRemovingOldState(t *testing.T) {
	t.Parallel()
	for _, fail := range []bool{false, true} {
		fixture := &leaseFixture{}
		lease := testLease()
		if err := applyLease(lease, fixture.ops()); err != nil {
			t.Fatal(err)
		}
		old := fixture.routes[0]
		unrelated := old
		unrelated.Protocol = unix.RTPROT_STATIC
		unrelated.Priority++
		fixture.routes = append(fixture.routes, unrelated)
		fixture.changes, fixture.failReplace = nil, fail
		lease.Address, lease.StaticRoutes[0] = "192.0.2.3", "198.51.100.0/24"
		err := applyLease(lease, fixture.ops())
		if fail {
			assertFailedReplacementKeepsOldState(t, fixture, err, []netlink.Route{old, unrelated})

			continue
		}
		assertReplacementRetiredOldState(t, fixture, err, lease.Address)
	}
}

func assertFailedReplacementKeepsOldState(t *testing.T, fixture *leaseFixture, err error, wantRoutes []netlink.Route) {
	t.Helper()
	if err == nil {
		t.Fatal("replacement error ignored")
	}
	if !reflect.DeepEqual(fixture.routes, wantRoutes) {
		t.Fatal("failed replacement removed old routes")
	}
	if len(fixture.addresses) != 2 {
		t.Fatal("failed replacement removed old address")
	}
}

func assertReplacementRetiredOldState(t *testing.T, fixture *leaseFixture, err error, address string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"address", "up", "replace-route", "delete-route", "delete-address", "address"}
	if !reflect.DeepEqual(fixture.changes, want) {
		t.Fatalf("order: %v", fixture.changes)
	}
	if len(fixture.addresses) != 1 || fixture.addresses[0].IP.String() != address {
		t.Fatal("stale address retained")
	}
	if len(fixture.routes) != 2 || fixture.routes[0].Protocol != unix.RTPROT_STATIC {
		t.Fatal("unrelated static route removed")
	}
}

type routePolicyCase struct {
	name            string
	staticRoutes    []string
	prefixLength    int
	policy          config.RoutePolicy
	natDestinations []string
	want            []string
}

func routePolicyCases() []routePolicyCase {
	return []routePolicyCase{
		{
			name:         "host lease keeps the gateway reachable",
			staticRoutes: []string{"213.75.112.0/21", "192.0.2.1"},
			prefixLength: 32,
			policy:       config.RoutesAllowDefault,
			want:         []string{"192.0.2.1/32 on-link metric 252", "213.75.112.0/21 via 192.0.2.1 metric 252"},
		},
		{
			name:         "host lease adds the gateway once for several destinations",
			staticRoutes: []string{"213.75.112.0/21", "192.0.2.1", "217.166.0.0/16", "192.0.2.1"},
			prefixLength: 32,
			policy:       config.RoutesAllowDefault,
			want:         []string{"192.0.2.1/32 on-link metric 252", "213.75.112.0/21 via 192.0.2.1 metric 252", "217.166.0.0/16 via 192.0.2.1 metric 253"},
		},
		{name: "router option stays off when no default is permitted", prefixLength: 24, policy: config.RoutesNoDefault},
		{
			name:         "router option when a default is permitted",
			prefixLength: 24,
			policy:       config.RoutesAllowDefault,
			want:         []string{"0.0.0.0/0 via 192.0.2.254 metric 252"},
		},
		{
			name:         "an RFC3442 default obeys the policy like the router option",
			staticRoutes: []string{"0.0.0.0/0", "192.0.2.1"},
			prefixLength: 24,
			policy:       config.RoutesNoDefault,
		},
		{
			name:         "an RFC3442 default installs when a default is permitted",
			staticRoutes: []string{"0.0.0.0/0", "192.0.2.1"},
			prefixLength: 24,
			policy:       config.RoutesAllowDefault,
			want:         []string{"0.0.0.0/0 via 192.0.2.1 metric 252"},
		},
		{
			name:         "suppressing the default keeps the specific RFC3442 routes",
			staticRoutes: []string{"0.0.0.0/0", "192.0.2.1", "213.75.112.0/21", "192.0.2.1"},
			prefixLength: 24,
			policy:       config.RoutesNoDefault,
			want:         []string{"213.75.112.0/21 via 192.0.2.1 metric 253"},
		},
		{
			name:         "a migrated NO_GATEWAY opt-out installs no RFC3442 route",
			staticRoutes: []string{"0.0.0.0/0", "192.0.2.1", "213.75.112.0/21", "192.0.2.1"},
			prefixLength: 24,
			policy:       config.RoutesNone,
		},
		{
			name:         "a migrated NO_GATEWAY opt-out installs no router option",
			prefixLength: 24,
			policy:       config.RoutesNone,
		},
	}
}

func natDestinationRoutePolicyCases() []routePolicyCase {
	return []routePolicyCase{
		{
			name:            "allow-default installs the router default beside configured destinations",
			prefixLength:    24,
			policy:          config.RoutesAllowDefault,
			natDestinations: []string{"198.18.0.0/15", "203.0.113.0/24"},
			want:            []string{"0.0.0.0/0 via 192.0.2.254 metric 252"},
		},
		{
			name:            "the router option routes only the NAT destinations",
			prefixLength:    24,
			policy:          config.RoutesNATDestinations,
			natDestinations: []string{"198.18.0.0/15", "203.0.113.0/24"},
			want:            []string{"198.18.0.0/15 via 192.0.2.254 metric 252", "203.0.113.0/24 via 192.0.2.254 metric 253"},
		},
		{
			name:            "a host lease keeps the router reachable for the NAT destinations",
			prefixLength:    32,
			policy:          config.RoutesNATDestinations,
			natDestinations: []string{"198.18.0.0/15"},
			want:            []string{"192.0.2.254/32 on-link metric 252", "198.18.0.0/15 via 192.0.2.254 metric 252"},
		},
		{
			name:            "RFC3442 routes take precedence over the NAT destinations",
			staticRoutes:    []string{"198.51.100.128/25", "192.0.2.1"},
			prefixLength:    24,
			policy:          config.RoutesNATDestinations,
			natDestinations: []string{"198.18.0.0/15", "203.0.113.0/24"},
			want:            []string{"198.51.100.128/25 via 192.0.2.1 metric 252"},
		},
		{
			name:         "the router option installs a default without NAT destinations",
			prefixLength: 24,
			policy:       config.RoutesNATDestinations,
			want:         []string{"0.0.0.0/0 via 192.0.2.254 metric 252"},
		},
	}
}

func TestLeaseRoutePolicies(t *testing.T) {
	t.Parallel()
	for _, test := range slices.Concat(routePolicyCases(), natDestinationRoutePolicyCases()) {
		lease := testLease()
		lease.Routers = []string{"192.0.2.254"}
		lease.StaticRoutes = test.staticRoutes
		routes, err := leaseRoutes(lease, 52, test.prefixLength, LeaseRouting{Policy: test.policy, RouterOptionDestinations: test.natDestinations})
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		if got := describeRoutes(routes); !slices.Equal(got, test.want) {
			t.Fatalf("%s: %v", test.name, got)
		}
	}
}

func describeRoutes(routes []netlink.Route) []string {
	described := make([]string, 0, len(routes))
	for _, route := range routes {
		via := "on-link"
		if len(route.Gw) != 0 {
			via = "via " + route.Gw.String()
		}
		described = append(described, fmt.Sprintf("%s %s metric %d", route.Dst, via, route.Priority))
	}

	return described
}

func TestDeconfigRemovesLeaseState(t *testing.T) {
	t.Parallel()
	fixture := &leaseFixture{}
	lease := testLease()
	err := applyLease(lease, fixture.ops())
	if err != nil {
		t.Fatal(err)
	}
	lease.Action = "deconfig"
	err = applyLease(lease, fixture.ops())
	if err != nil {
		t.Fatal(err)
	}
	if len(fixture.routes) != 0 || len(fixture.addresses) != 0 {
		t.Fatal("lease state retained after deconfig")
	}
}

func uplinkAddress() netlink.Addr {
	return netlink.Addr{IPNet: &net.IPNet{IP: net.ParseIP("203.0.113.10").To4(), Mask: net.CIDRMask(24, 32)}}
}

func borrowedFixture() (*leaseFixture, leaseOperations) {
	fixture := &leaseFixture{addresses: []netlink.Addr{uplinkAddress()}}
	ops := fixture.ops()
	ops.link = func(string) (netlink.Link, error) { return borrowedLink(), nil }

	return fixture, ops
}

// A host lease on a borrowed link needs the gateway route once, since a
// second add of the same route is refused by the kernel.
func TestBorrowedHostLeaseSharesOneGatewayRoute(t *testing.T) {
	t.Parallel()
	fixture, ops := borrowedFixture()
	lease := testLease()
	lease.Mask = "32"
	lease.StaticRoutes = []string{"213.75.112.0/21", "192.0.2.1", "217.166.0.0/16", "192.0.2.1"}
	if err := applyLeaseChange(&lease, Lease{}, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
		t.Fatal(err)
	}
	want := []string{"192.0.2.1/32 on-link metric 252", "213.75.112.0/21 via 192.0.2.1 metric 252", "217.166.0.0/16 via 192.0.2.1 metric 253"}
	if got := describeRoutes(fixture.routes); !slices.Equal(got, want) {
		t.Fatalf("routes: %v", got)
	}
	if len(lease.ManagedRoutes) != len(want) {
		t.Fatalf("managed routes: %v", describeRoutes(lease.ManagedRoutes))
	}
}

func TestStaticRoutesLeaveForeignRoutesAlone(t *testing.T) {
	t.Parallel()
	value := config.Config{}
	value.WAN.StaticRoutes = []string{"213.75.112.0/21"}
	foreign, err := dhcpRoute(7, "213.75.112.0/21", "192.0.2.254", 0)
	if err != nil {
		t.Fatal(err)
	}
	foreign.Protocol = unix.RTPROT_STATIC
	fixture := &leaseFixture{routes: []netlink.Route{foreign}}
	if err := applyStaticRoutes(value, ownedLink(), true, &StaticOwnership{}, fixture.ops()); !errors.Is(err, errForeignStaticRoute) {
		t.Fatalf("foreign route replaced: %v", err)
	}
	if len(fixture.changes) != 0 || !reflect.DeepEqual(fixture.routes, []netlink.Route{foreign}) {
		t.Fatalf("foreign route changed: %v / %v", fixture.changes, fixture.routes)
	}
}

func TestStaticRoutesAddOnceAndKeepTheirOwn(t *testing.T) {
	t.Parallel()
	value := config.Config{}
	value.WAN.StaticRoutes = []string{"213.75.112.0/21", "217.166.0.0/16"}
	other, err := dhcpRoute(7, "213.75.112.0/21", "192.0.2.254", 10)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &leaseFixture{routes: []netlink.Route{other}}
	if err := applyStaticRoutes(value, ownedLink(), true, &StaticOwnership{}, fixture.ops()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fixture.changes, []string{"replace-route", "replace-route"}) || len(fixture.routes) != 3 {
		t.Fatalf("first application: %v / %v", fixture.changes, describeRoutes(fixture.routes))
	}
	assertMarkedStaticRoutes(t, fixture.routes[1:])
	fixture.changes = nil
	if err := applyStaticRoutes(value, ownedLink(), true, &StaticOwnership{}, fixture.ops()); err != nil {
		t.Fatal(err)
	}
	if len(fixture.changes) != 0 || len(fixture.routes) != 3 {
		t.Fatalf("second application: %v / %v", fixture.changes, describeRoutes(fixture.routes))
	}
}

func assertMarkedStaticRoutes(t *testing.T, routes []netlink.Route) {
	t.Helper()
	for _, route := range routes {
		if route.LinkIndex != 52 || len(route.Gw) != 0 || int(route.Protocol) != routeProtocolStatic {
			t.Fatalf("static route attributes: %+v", route)
		}
	}
}

// A route an earlier version installed on the same interface is replaced by a
// marked one. v4 ran `ip route add` without a protocol, and ip then sets
// protocol boot. A route with protocol static is adopted the same way.
func TestStaticRoutesAdoptUnmarkedRoutesOnTheirInterface(t *testing.T) {
	t.Parallel()
	for name, protocol := range map[string]netlink.RouteProtocol{"boot": unix.RTPROT_BOOT, "static": unix.RTPROT_STATIC} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			value := config.Config{}
			value.WAN.StaticRoutes = []string{"213.75.112.0/21"}
			legacy, err := dhcpRoute(52, "213.75.112.0/21", "0.0.0.0", 0)
			if err != nil {
				t.Fatal(err)
			}
			legacy.Protocol = protocol
			fixture := &leaseFixture{routes: []netlink.Route{legacy}}
			if err := applyStaticRoutes(value, ownedLink(), false, &StaticOwnership{}, fixture.ops()); !errors.Is(err, errForeignStaticRoute) {
				t.Fatalf("unmarked route adopted after the adoption window: %v", err)
			}
			if len(fixture.changes) != 0 {
				t.Fatalf("refused adoption changed routes: %v", fixture.changes)
			}
			if err := applyStaticRoutes(value, ownedLink(), true, &StaticOwnership{}, fixture.ops()); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(fixture.changes, []string{"delete-route", "replace-route"}) || len(fixture.routes) != 1 {
				t.Fatalf("adoption: %v / %v", fixture.changes, describeRoutes(fixture.routes))
			}
			assertMarkedStaticRoutes(t, fixture.routes)
		})
	}
}

// Marked routes that are no longer configured, or sit on another interface
// after the uplink changed, are removed; a stop removes them all.
// The kernel accepts only a network address as a route destination, so a
// configured prefix with host bits set routes its network. A destination
// listed twice is added once.
func TestStaticRoutesMaskAndDeduplicateTheConfiguredPrefixes(t *testing.T) {
	t.Parallel()
	value := config.Config{}
	value.WAN.StaticRoutes = []string{"198.51.100.7/24", "203.0.113.9/32", "198.51.100.0/24", "203.0.113.9/32"}
	routes, err := staticRoutes(value, 52)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(routes))
	for _, route := range routes {
		got = append(got, route.Dst.String())
	}
	if !reflect.DeepEqual(got, []string{"198.51.100.0/24", "203.0.113.9/32"}) {
		t.Fatalf("static route destinations = %v", got)
	}
}

func TestStaticRoutesInstallADuplicatedDestinationOnce(t *testing.T) {
	t.Parallel()
	value := config.Config{}
	value.WAN.StaticRoutes = []string{"198.51.100.0/24", "198.51.100.0/24"}
	fixture := &leaseFixture{}
	if err := applyStaticRoutes(value, ownedLink(), false, &StaticOwnership{}, fixture.ops()); err != nil {
		t.Fatalf("duplicated static route: %v", err)
	}
	if len(fixture.routes) != 1 {
		t.Fatalf("routes installed: %v", describeRoutes(fixture.routes))
	}
}

func TestStaticRoutesRetireTheirOwnObsoleteRoutes(t *testing.T) {
	t.Parallel()
	value := config.Config{}
	value.WAN.StaticRoutes = []string{"213.75.112.0/21"}
	moved, err := dhcpRoute(7, "213.75.112.0/21", "0.0.0.0", 0)
	if err != nil {
		t.Fatal(err)
	}
	dropped, err := dhcpRoute(52, "217.166.0.0/16", "0.0.0.0", 0)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := dhcpRoute(7, "198.51.100.0/24", "192.0.2.254", 0)
	if err != nil {
		t.Fatal(err)
	}
	moved.Protocol, dropped.Protocol = routeProtocolStatic, routeProtocolStatic
	fixture := &leaseFixture{routes: []netlink.Route{moved, dropped, foreign}}
	ownership := &StaticOwnership{Routes: []netlink.Route{moved, dropped}}
	if err := applyStaticRoutes(value, ownedLink(), true, ownership, fixture.ops()); err != nil {
		t.Fatal(err)
	}
	if got := describeRoutes(fixture.routes); !slices.Equal(got, []string{"198.51.100.0/24 via 192.0.2.254 metric 0", "213.75.112.0/21 on-link metric 0"}) {
		t.Fatalf("after reconfiguration: %v", got)
	}
	assertMarkedStaticRoutes(t, fixture.routes[1:])
	if err := removeStatic(ownedLink(), ownership, fixture.ops()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fixture.routes, []netlink.Route{foreign}) {
		t.Fatalf("after stop: %v", describeRoutes(fixture.routes))
	}
	if len(ownership.Routes) != 0 {
		t.Fatalf("stop left routes in ownership: %v", describeRoutes(ownership.Routes))
	}
}

// Another owner can mark its routes with the same protocol number. Start and
// stop retire only the routes in ownership.
func TestStaticRoutesLeaveUnrecordedMarkedRoutesAlone(t *testing.T) {
	t.Parallel()
	value := config.Config{}
	value.WAN.StaticRoutes = []string{"213.75.112.0/21"}
	administrator, err := dhcpRoute(7, "198.18.0.0/15", "0.0.0.0", 0)
	if err != nil {
		t.Fatal(err)
	}
	administrator.Protocol = routeProtocolStatic
	fixture := &leaseFixture{routes: []netlink.Route{administrator}}
	ownership := &StaticOwnership{}
	if err := applyStaticRoutes(value, ownedLink(), false, ownership, fixture.ops()); err != nil {
		t.Fatal(err)
	}
	if got := describeRoutes(fixture.routes); !slices.Equal(got, []string{"198.18.0.0/15 on-link metric 0", "213.75.112.0/21 on-link metric 0"}) {
		t.Fatalf("after start: %v", got)
	}
	if got := describeRoutes(ownership.Routes); !slices.Equal(got, []string{"213.75.112.0/21 on-link metric 0"}) {
		t.Fatalf("routes in ownership: %v", got)
	}
	if err := removeStatic(ownedLink(), ownership, fixture.ops()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fixture.routes, []netlink.Route{administrator}) {
		t.Fatalf("after stop: %v", describeRoutes(fixture.routes))
	}
}

func staticAddressing(t *testing.T, address string) (config.Config, config.Addressing) {
	t.Helper()
	value := config.Config{WAN: config.WAN{StaticAddress: address}}
	addressing, err := value.WAN.Addressing()
	if err != nil {
		t.Fatal(err)
	}

	return value, addressing
}

// A stop removes the static address from a borrowed link, such as the
// untagged uplink of BT.
func TestStaticAddressOnABorrowedLinkLeavesWithTheRun(t *testing.T) {
	t.Parallel()
	value, addressing := staticAddressing(t, "10.20.30.2/24")
	fixture, ops := borrowedFixture()
	ownership := &StaticOwnership{}
	if err := applyStatic(value, addressing, borrowedLink(), false, ownership, ops); err != nil {
		t.Fatal(err)
	}
	if len(fixture.addresses) != 2 || len(ownership.Addresses) != 1 {
		t.Fatalf("after start: addresses %v, ownership %v", fixture.addresses, ownership.Addresses)
	}
	if err := removeStatic(borrowedLink(), ownership, ops); err != nil {
		t.Fatal(err)
	}
	if len(fixture.addresses) != 1 || !sameAddress(fixture.addresses[0], uplinkAddress()) {
		t.Fatalf("after stop: %v", fixture.addresses)
	}
}

// An address the firmware had put on a borrowed link before the run stays
// after the run stops.
func TestStaticAddressOnABorrowedLinkKeepsTheFirmwareAddress(t *testing.T) {
	t.Parallel()
	value, addressing := staticAddressing(t, "10.20.30.2/24")
	fixture, ops := borrowedFixture()
	firmware := *staticAddress(addressing.Static())
	fixture.addresses = append(fixture.addresses, firmware)
	ownership := &StaticOwnership{}
	if err := applyStatic(value, addressing, borrowedLink(), false, ownership, ops); err != nil {
		t.Fatal(err)
	}
	if len(ownership.Addresses) != 0 {
		t.Fatalf("ownership claims the firmware address: %v", ownership.Addresses)
	}
	if err := removeStatic(borrowedLink(), ownership, ops); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(fixture.addresses, func(address netlink.Addr) bool { return sameAddress(address, firmware) }) {
		t.Fatalf("stop removed the firmware's address: %v", fixture.addresses)
	}
}

// An earlier build left its static address on the uplink after a stop. A
// claim before the first start puts that address in ownership, and the next
// stop removes it.
func TestClaimedStaticAddressLeavesWithTheRun(t *testing.T) {
	t.Parallel()
	value, addressing := staticAddressing(t, "10.20.30.2/24")
	fixture, ops := borrowedFixture()
	fixture.addresses = append(fixture.addresses, *staticAddress(addressing.Static()))
	ownership := &StaticOwnership{}
	ownership.Claim(addressing.Static())
	ownership.Claim(addressing.Static())
	if err := applyStatic(value, addressing, borrowedLink(), false, ownership, ops); err != nil {
		t.Fatal(err)
	}
	if len(ownership.Addresses) != 1 {
		t.Fatalf("addresses in ownership: %v", ownership.Addresses)
	}
	if err := removeStatic(borrowedLink(), ownership, ops); err != nil {
		t.Fatal(err)
	}
	if len(fixture.addresses) != 1 || !sameAddress(fixture.addresses[0], uplinkAddress()) {
		t.Fatalf("after stop: %v", fixture.addresses)
	}
}

// A new static address on a borrowed link retires the address in ownership
// from the previous configuration.
func TestStaticAddressChangeRetiresTheRecordedAddress(t *testing.T) {
	t.Parallel()
	value, addressing := staticAddressing(t, "10.20.30.2/24")
	fixture, ops := borrowedFixture()
	ownership := &StaticOwnership{}
	if err := applyStatic(value, addressing, borrowedLink(), false, ownership, ops); err != nil {
		t.Fatal(err)
	}
	value, addressing = staticAddressing(t, "10.20.31.2/24")
	if err := applyStatic(value, addressing, borrowedLink(), false, ownership, ops); err != nil {
		t.Fatal(err)
	}
	want := []netlink.Addr{uplinkAddress(), *staticAddress(addressing.Static())}
	if len(fixture.addresses) != len(want) || !sameAddress(fixture.addresses[0], want[0]) || !sameAddress(fixture.addresses[1], want[1]) {
		t.Fatalf("addresses after the change: %v", fixture.addresses)
	}
	if len(ownership.Addresses) != 1 || !sameAddress(ownership.Addresses[0], want[1]) {
		t.Fatalf("addresses in ownership: %v", ownership.Addresses)
	}
}

// A lease on an interface the firmware owns, such as an untagged uplink, must
// leave the addresses the firmware put there alone.
func TestBorrowedInterfaceKeepsForeignAddresses(t *testing.T) {
	t.Parallel()
	fixture, ops := borrowedFixture()
	lease := testLease()
	if err := applyLeaseChange(&lease, Lease{}, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(fixture.changes, "address") || slices.Contains(fixture.changes, "delete-address") {
		t.Fatalf("borrowed interface changes: %v", fixture.changes)
	}
	if len(fixture.addresses) != 2 {
		t.Fatalf("uplink address lost: %v", fixture.addresses)
	}
	deconfig := Lease{Action: "deconfig", Interface: lease.Interface}
	if err := applyLeaseChange(&deconfig, lease, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
		t.Fatal(err)
	}
	if len(fixture.addresses) != 1 || !sameAddress(fixture.addresses[0], uplinkAddress()) {
		t.Fatalf("deconfig on a borrowed interface left %v", fixture.addresses)
	}
	fixture.changes = nil
	if err := applyLease(deconfig, ops); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(fixture.changes, "delete-address") {
		t.Fatalf("deconfig without a known address deleted one: %v", fixture.changes)
	}
}

// When a lease moves to another address, the previous lease's address is the
// one thing on a borrowed interface this program retires.
func TestBorrowedInterfaceRetiresThePreviousLeaseAddress(t *testing.T) {
	t.Parallel()
	fixture, ops := borrowedFixture()
	lease := testLease()
	if err := applyLeaseChange(&lease, Lease{}, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
		t.Fatal(err)
	}
	moved := lease
	moved.Address = "192.0.2.3"
	if err := applyLeaseChange(&moved, lease, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
		t.Fatal(err)
	}
	movedAddress, _, err := leaseAddress(moved)
	if err != nil {
		t.Fatal(err)
	}
	if len(fixture.addresses) != 2 || !sameAddress(fixture.addresses[0], uplinkAddress()) || !sameAddress(fixture.addresses[1], *movedAddress) {
		t.Fatalf("a moved lease on a borrowed interface left %v", fixture.addresses)
	}
	fixture.changes = nil
	if err := applyLeaseChange(&moved, moved, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(fixture.changes, "delete-address") {
		t.Fatalf("an unchanged renewal deleted an address: %v", fixture.changes)
	}
}

func TestNATDestinationRoutesFollowTheRouterAndLeaveWithTheLease(t *testing.T) {
	t.Parallel()
	fixture := &leaseFixture{}
	ops := fixture.ops()
	routing := LeaseRouting{Policy: config.RoutesNATDestinations, RouterOptionDestinations: []string{"198.18.0.0/15", "203.0.113.0/24"}}
	lease := testLease()
	lease.StaticRoutes = nil
	lease.Routers = []string{"192.0.2.254"}
	if err := applyLeaseChange(&lease, Lease{}, routing, ops); err != nil {
		t.Fatal(err)
	}
	want := []string{"198.18.0.0/15 via 192.0.2.254 metric 252", "203.0.113.0/24 via 192.0.2.254 metric 253"}
	if got := describeRoutes(fixture.routes); !slices.Equal(got, want) {
		t.Fatalf("bound routes: %v", got)
	}
	renewed := lease
	renewed.Routers = []string{"192.0.2.1"}
	if err := applyLeaseChange(&renewed, lease, routing, ops); err != nil {
		t.Fatal(err)
	}
	want = []string{"198.18.0.0/15 via 192.0.2.1 metric 252", "203.0.113.0/24 via 192.0.2.1 metric 253"}
	if got := describeRoutes(fixture.routes); !slices.Equal(got, want) {
		t.Fatalf("renewed routes: %v", got)
	}
	deconfig := Lease{Action: "deconfig", Interface: lease.Interface}
	if err := applyLeaseChange(&deconfig, renewed, routing, ops); err != nil {
		t.Fatal(err)
	}
	if len(fixture.routes) != 0 {
		t.Fatalf("routes left after deconfig: %v", describeRoutes(fixture.routes))
	}
}

func applyLease(lease Lease, ops leaseOperations) error {
	return applyLeaseChange(&lease, Lease{}, LeaseRouting{Policy: config.RoutesAllowDefault}, ops)
}

func TestOwnedVLANRequiresOwnershipAlias(t *testing.T) {
	t.Parallel()
	marked := &netlink.Vlan{Alias: linkAlias, ParentIndex: 3, VlanId: 6}
	same := &netlink.Vlan{ParentIndex: 2, VlanId: 4}
	foreign := &netlink.Vlan{ParentIndex: 2, VlanId: 6}
	otherParent := &netlink.Vlan{ParentIndex: 9, VlanId: 4}
	for name, test := range map[string]struct {
		vlan *netlink.Vlan
		want bool
	}{
		"marked link on another parent": {marked, true},
		"unmarked configured VLAN":      {same, false},
		"internet VLAN with our name":   {foreign, false},
		"configured ID on another port": {otherParent, false},
	} {
		if got := owned(test.vlan); got != test.want {
			t.Errorf("%s: owned = %t, want %t", name, got, test.want)
		}
	}
}

func TestLeaseSurvivesPrimaryAddressCleanup(t *testing.T) {
	t.Parallel()
	fixture := &leaseFixture{dropSecondary: true}
	lease := testLease()
	err := applyLease(lease, fixture.ops())
	if err != nil {
		t.Fatal(err)
	}
	lease.Address = "192.0.2.3"
	err = applyLease(lease, fixture.ops())
	if err != nil {
		t.Fatal(err)
	}
	if len(fixture.addresses) != 1 || fixture.addresses[0].IP.String() != lease.Address || len(fixture.routes) != 1 {
		t.Fatalf("new lease lost after primary cleanup: addresses=%v routes=%v", fixture.addresses, fixture.routes)
	}
}

func TestGatewayChangeReplacesRouteWithoutDeletingReplacement(t *testing.T) {
	t.Parallel()
	fixture := &leaseFixture{}
	lease := testLease()
	err := applyLease(lease, fixture.ops())
	if err != nil {
		t.Fatal(err)
	}
	fixture.changes = nil
	lease.StaticRoutes[1] = "192.0.2.254"
	err = applyLease(lease, fixture.ops())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fixture.changes, []string{"address", "up", "replace-route"}) {
		t.Fatalf("gateway change deleted a route: %v", fixture.changes)
	}
	if len(fixture.routes) != 1 || fixture.routes[0].Gw.String() != "192.0.2.254" {
		t.Fatalf("replacement missing: %v", fixture.routes)
	}
}

func TestBorrowedLeaseKeepsForeignDHCPRoutes(t *testing.T) {
	fixture, ops := borrowedFixture()
	foreign, err := dhcpRoute(52, "203.0.113.0/24", "203.0.113.1", 252)
	if err != nil {
		t.Fatal(err)
	}
	fixture.routes = []netlink.Route{foreign}
	lease := testLease()
	if err := applyLeaseChange(&lease, Lease{}, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(fixture.routes, func(route netlink.Route) bool { return leaseRouteIdentity(route) == leaseRouteIdentity(foreign) }) {
		t.Fatal("foreign DHCP route removed during lease application")
	}
	if err := applyLease(Lease{Action: "deconfig", Interface: lease.Interface}, ops); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(fixture.routes, func(route netlink.Route) bool { return leaseRouteIdentity(route) == leaseRouteIdentity(foreign) }) {
		t.Fatal("foreign DHCP route removed during deconfig")
	}
}

func TestBorrowedLeaseRefusesForeignRouteCollision(t *testing.T) {
	for _, gateway := range []string{"192.0.2.1", "192.0.2.254"} {
		t.Run(gateway, func(t *testing.T) {
			fixture, ops := borrowedFixture()
			foreign, err := dhcpRoute(52, "213.75.112.0/21", gateway, 252)
			if err != nil {
				t.Fatal(err)
			}
			fixture.routes = []netlink.Route{foreign}
			if err := applyLease(testLease(), ops); err == nil {
				t.Fatal("foreign route collision accepted")
			}
			if len(fixture.changes) != 0 {
				t.Fatalf("collision mutated network: %v", fixture.changes)
			}
		})
	}
}

func TestResetBorrowedLeaseDoesNotAccessNetwork(t *testing.T) {
	if err := ResetLease(borrowedLink()); err != nil {
		t.Fatal(err)
	}
}

func (f *leaseFixture) addRoute(r *netlink.Route) error {
	for _, old := range f.routes {
		if leaseRouteKey(old) == leaseRouteKey(*r) {
			return unix.EEXIST
		}
	}
	return f.replaceRoute(r)
}

func TestBorrowedLeaseRetiresOnlyRecordedRoutes(t *testing.T) {
	fixture, ops := borrowedFixture()
	lease := testLease()
	// The default was advertised but policy refused it. A firmware route with
	// exactly those advertised attributes must not be treated as ours later.
	lease.StaticRoutes = []string{"213.75.112.0/21", "192.0.2.1", "0.0.0.0/0", "192.0.2.1"}
	foreign, err := dhcpRoute(52, "0.0.0.0/0", "192.0.2.1", 253)
	if err != nil {
		t.Fatal(err)
	}
	fixture.routes = []netlink.Route{foreign}
	if err := applyLeaseChange(&lease, Lease{}, LeaseRouting{Policy: config.RoutesNoDefault}, ops); err != nil {
		t.Fatal(err)
	}
	if len(lease.ManagedRoutes) != 1 {
		t.Fatalf("uninstalled routes claimed: %v", lease.ManagedRoutes)
	}
	deconfig := Lease{Action: "deconfig", Interface: lease.Interface}
	if err := applyLeaseChange(&deconfig, lease, LeaseRouting{Policy: config.RoutesNone}, ops); err != nil {
		t.Fatal(err)
	}
	if len(fixture.routes) != 1 || !reflect.DeepEqual(fixture.routes[0], foreign) {
		t.Fatalf("foreign route changed: %v", fixture.routes)
	}
}

func TestBorrowedLeaseOwnsItsRoutesWhileTheKernelReportsLinkOrOffloadState(t *testing.T) {
	for name, flags := range map[string]int{
		"linkdown":           unix.RTNH_F_LINKDOWN,
		"linkdown and dead":  unix.RTNH_F_LINKDOWN | unix.RTNH_F_DEAD,
		"nexthop offload":    unix.RTNH_F_OFFLOAD | unix.RTNH_F_TRAP,
		"route offload":      unix.RTM_F_OFFLOAD | unix.RTM_F_TRAP,
		"route offload fail": unix.RTM_F_OFFLOAD_FAILED,
	} {
		t.Run(name, func(t *testing.T) {
			fixture, ops := borrowedFixture()
			lease := testLease()
			if err := applyLeaseChange(&lease, Lease{}, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
				t.Fatal(err)
			}
			for i := range fixture.routes {
				fixture.routes[i].Flags |= flags
			}
			renewed := testLease()
			if err := applyLeaseChange(&renewed, lease, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
				t.Fatalf("renewal refused the routes of the previous lease with kernel flags %#x: %v", flags, err)
			}
			deconfig := Lease{Action: "deconfig", Interface: lease.Interface}
			if err := applyLeaseChange(&deconfig, renewed, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
				t.Fatal(err)
			}
			if len(fixture.routes) != 0 {
				t.Fatalf("deconfig left the routes of the lease with kernel flags %#x: %v", flags, describeRoutes(fixture.routes))
			}
		})
	}
}

func TestBorrowedLeasePreservesForeignReplacement(t *testing.T) {
	for field, replace := range map[string]func(*netlink.Route){
		"gateway": func(route *netlink.Route) { route.Gw = net.ParseIP("192.0.2.254").To4() },
		"source":  func(route *netlink.Route) { route.Src = net.ParseIP("192.0.2.99").To4() },
		"mtu":     func(route *netlink.Route) { route.MTU = 1400 },
		"onlink":  func(route *netlink.Route) { route.Flags |= unix.RTNH_F_ONLINK },
	} {
		t.Run(field, func(t *testing.T) {
			checkForeignReplacement(t, replace)
		})
	}
}

func checkForeignReplacement(t *testing.T, replace func(*netlink.Route)) {
	t.Helper()
	fixture, ops := borrowedFixture()
	lease := testLease()
	if err := applyLeaseChange(&lease, Lease{}, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
		t.Fatal(err)
	}
	replace(&fixture.routes[0])
	replaced := fixture.routes[0]
	fixture.changes = nil
	renewed := testLease()
	if err := applyLeaseChange(&renewed, lease, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); !errors.Is(err, errForeignRoute) {
		t.Fatalf("foreign replacement accepted: %v", err)
	}
	if len(fixture.changes) != 0 {
		t.Fatalf("foreign replacement mutated: %v", fixture.changes)
	}
	deconfig := Lease{Action: "deconfig", Interface: lease.Interface}
	if err := applyLeaseChange(&deconfig, lease, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
		t.Fatal(err)
	}
	if len(fixture.routes) != 1 || !reflect.DeepEqual(fixture.routes[0], replaced) {
		t.Fatalf("foreign replacement deleted: %v", fixture.routes)
	}
}

func TestBorrowedLeaseRetainsOwnershipAfterPartialFailure(t *testing.T) {
	fixture, ops := borrowedFixture()
	lease := testLease()
	if err := applyLeaseChange(&lease, Lease{}, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
		t.Fatal(err)
	}
	changed := testLease()
	changed.StaticRoutes = []string{"198.51.100.0/24", "192.0.2.1", "203.0.113.0/24", "192.0.2.1"}
	calls := 0
	ops.addRoute = func(route *netlink.Route) error {
		calls++
		if calls == 2 {
			return errInjectedFailure
		}
		return fixture.addRoute(route)
	}
	if err := applyLeaseChange(&changed, lease, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); !errors.Is(err, errInjectedFailure) {
		t.Fatalf("missing failure: %v", err)
	}
	if len(changed.ManagedRoutes) != 2 {
		t.Fatalf("partial ownership lost: %v", changed.ManagedRoutes)
	}
	deconfig := Lease{Action: "deconfig", Interface: changed.Interface}
	if err := applyLeaseChange(&deconfig, changed, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
		t.Fatal(err)
	}
	if len(fixture.routes) != 0 {
		t.Fatalf("partial routes leaked: %v", fixture.routes)
	}
}

func TestBorrowedFailedLeaseCannotClaimForeignAddress(t *testing.T) {
	fixture, ops := borrowedFixture()
	previous := testLease()
	if err := applyLeaseChange(&previous, Lease{}, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
		t.Fatal(err)
	}
	proposal := testLease()
	proposal.Address = uplinkAddress().IP.String()
	if err := applyLeaseChange(&proposal, previous, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); !errors.Is(err, errForeignAddress) {
		t.Fatalf("foreign address accepted: %v", err)
	}
	// The failed proposal is the hook's next persisted record. Deconfig may
	// retire the old applied address, never the address merely proposed.
	deconfig := Lease{Action: "deconfig", Interface: proposal.Interface}
	if err := applyLeaseChange(&deconfig, proposal, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
		t.Fatal(err)
	}
	if len(fixture.addresses) != 1 || !sameAddress(fixture.addresses[0], uplinkAddress()) {
		t.Fatalf("failed lease deleted foreign address: %v", fixture.addresses)
	}
}

func TestBorrowedLeaseExclusiveAddRejectsConcurrentForeignRoute(t *testing.T) {
	fixture, ops := borrowedFixture()
	lease := testLease()
	ops.addRoute = func(route *netlink.Route) error {
		foreign := *route
		foreign.Gw = net.ParseIP("192.0.2.254").To4()
		fixture.routes = append(fixture.routes, foreign)
		return fixture.addRoute(route)
	}
	if err := applyLeaseChange(&lease, Lease{}, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); !errors.Is(err, unix.EEXIST) {
		t.Fatalf("concurrent collision accepted: %v", err)
	}
	if len(lease.ManagedRoutes) != 0 || len(fixture.routes) != 1 || fixture.routes[0].Gw.String() != "192.0.2.254" {
		t.Fatalf("concurrent foreign route claimed/replaced: %v / %v", lease.ManagedRoutes, fixture.routes)
	}
}

func (f *leaseFixture) deleteRouteAnotherRemoverDeletedFirst(r *netlink.Route) error {
	if err := f.deleteRoute(r); err != nil {
		return err
	}
	return unix.ESRCH
}

func (f *leaseFixture) deleteAddressAnotherRemoverDeletedFirst(link netlink.Link, a *netlink.Addr) error {
	if err := f.deleteAddress(link, a); err != nil {
		return err
	}
	return unix.EADDRNOTAVAIL
}

func failingRouteDeletion(*netlink.Route) error { return errInjectedNetlink }

func failingAddressDeletion(netlink.Link, *netlink.Addr) error { return errInjectedNetlink }

func recordedStaticRouteFixture(t *testing.T) (config.Config, netlink.Route, *leaseFixture, *StaticOwnership) {
	t.Helper()
	value := config.Config{}
	value.WAN.StaticRoutes = []string{"213.75.112.0/21"}
	dropped, err := dhcpRoute(52, "217.166.0.0/16", "0.0.0.0", 0)
	if err != nil {
		t.Fatal(err)
	}
	dropped.Protocol = routeProtocolStatic

	return value, dropped, &leaseFixture{routes: []netlink.Route{dropped}}, &StaticOwnership{Routes: []netlink.Route{dropped}}
}

func TestStaticRoutesTreatARecordedRouteTheKernelAlreadyRemovedAsRemoved(t *testing.T) {
	t.Parallel()
	value, _, fixture, ownership := recordedStaticRouteFixture(t)
	ops := fixture.ops()
	ops.deleteRoute = fixture.deleteRouteAnotherRemoverDeletedFirst
	if err := applyStaticRoutes(value, ownedLink(), false, ownership, ops); err != nil {
		t.Fatalf("start after the kernel removed a route in ownership: %v", err)
	}
	if got := describeRoutes(ownership.Routes); !slices.Equal(got, []string{"213.75.112.0/21 on-link metric 0"}) {
		t.Fatalf("routes in ownership after start: %v", got)
	}
	if err := removeStatic(ownedLink(), ownership, ops); err != nil {
		t.Fatalf("stop after the kernel removed a route in ownership: %v", err)
	}
	if len(fixture.routes) != 0 || len(ownership.Routes) != 0 {
		t.Fatalf("after stop: routes %v, ownership %v", describeRoutes(fixture.routes), describeRoutes(ownership.Routes))
	}
}

func TestStaticRoutesListTheRecordedRouteAfterAFailedDelete(t *testing.T) {
	t.Parallel()
	value, dropped, fixture, ownership := recordedStaticRouteFixture(t)
	ops := fixture.ops()
	ops.deleteRoute = failingRouteDeletion
	if err := applyStaticRoutes(value, ownedLink(), false, ownership, ops); !errors.Is(err, errInjectedNetlink) {
		t.Fatalf("failed delete of a route in ownership: %v", err)
	}
	if len(ownership.Routes) != 1 || !sameRouteKey(ownership.Routes[0], dropped) {
		t.Fatalf("ownership after a failed delete: %v", describeRoutes(ownership.Routes))
	}
}

func TestStaticRoutesAdoptionHandlesTheOutcomeOfTheUnmarkedRouteDelete(t *testing.T) {
	t.Parallel()
	for name, deletion := range map[string]func(*leaseFixture) func(*netlink.Route) error{
		"the kernel already removed the route": func(f *leaseFixture) func(*netlink.Route) error { return f.deleteRouteAnotherRemoverDeletedFirst },
		"the delete fails":                     func(*leaseFixture) func(*netlink.Route) error { return failingRouteDeletion },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			value := config.Config{}
			value.WAN.StaticRoutes = []string{"213.75.112.0/21"}
			unmarked, err := dhcpRoute(52, "213.75.112.0/21", "0.0.0.0", 0)
			if err != nil {
				t.Fatal(err)
			}
			unmarked.Protocol = unix.RTPROT_BOOT
			fixture := &leaseFixture{routes: []netlink.Route{unmarked}}
			ops := fixture.ops()
			ops.deleteRoute = deletion(fixture)
			err = applyStaticRoutes(value, ownedLink(), true, &StaticOwnership{}, ops)
			if name == "the delete fails" {
				if !errors.Is(err, errInjectedNetlink) || !strings.Contains(err.Error(), "retire the unmarked static route") {
					t.Fatalf("failed delete of the unmarked route: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("adoption after the kernel removed the unmarked route: %v", err)
			}
			if len(fixture.routes) != 1 {
				t.Fatalf("routes after adoption: %v", describeRoutes(fixture.routes))
			}
			assertMarkedStaticRoutes(t, fixture.routes)
		})
	}
}

func TestLeaseChangeHandlesTheOutcomeOfTheObsoleteRouteDelete(t *testing.T) {
	t.Parallel()
	for name, deletion := range map[string]func(*leaseFixture) func(*netlink.Route) error{
		"the kernel already removed the route": func(f *leaseFixture) func(*netlink.Route) error { return f.deleteRouteAnotherRemoverDeletedFirst },
		"the delete fails":                     func(*leaseFixture) func(*netlink.Route) error { return failingRouteDeletion },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := &leaseFixture{}
			lease := testLease()
			if err := applyLease(lease, fixture.ops()); err != nil {
				t.Fatal(err)
			}
			ops := fixture.ops()
			ops.deleteRoute = deletion(fixture)
			lease.StaticRoutes[0] = "198.51.100.0/24"
			err := applyLease(lease, ops)
			if name == "the delete fails" {
				if !errors.Is(err, errInjectedNetlink) || !strings.Contains(err.Error(), "remove obsolete DHCP route") {
					t.Fatalf("failed delete of the obsolete route: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("lease change after the kernel removed the obsolete route: %v", err)
			}
			if got := describeRoutes(fixture.routes); !slices.Equal(got, []string{"198.51.100.0/24 via 192.0.2.1 metric 252"}) {
				t.Fatalf("routes after the lease change: %v", got)
			}
		})
	}
}

func movedLeaseFixture(t *testing.T, borrowed bool) (*leaseFixture, leaseOperations, Lease, Lease) {
	t.Helper()
	fixture := &leaseFixture{}
	ops := fixture.ops()
	if borrowed {
		fixture, ops = borrowedFixture()
	}
	previous := testLease()
	if err := applyLeaseChange(&previous, Lease{}, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
		t.Fatal(err)
	}
	moved := previous
	moved.Address = "192.0.2.3"
	fixture.changes = nil

	return fixture, ops, previous, moved
}

func TestLeaseChangeSkipsTheRestoreWhenTheKernelAlreadyRemovedTheOldAddress(t *testing.T) {
	t.Parallel()
	for name, borrowed := range map[string]bool{"owned link": false, "borrowed link": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture, ops, previous, moved := movedLeaseFixture(t, borrowed)
			ops.deleteAddress = fixture.deleteAddressAnotherRemoverDeletedFirst
			if err := applyLeaseChange(&moved, previous, LeaseRouting{Policy: config.RoutesAllowDefault}, ops); err != nil {
				t.Fatalf("lease change after the kernel removed the old address: %v", err)
			}
			if !reflect.DeepEqual(fixture.changes, []string{"address", "up", "delete-address"}) {
				t.Fatalf("changes after an already absent old address: %v", fixture.changes)
			}
			if len(moved.ManagedAddresses) != 1 || moved.ManagedAddresses[0].IP.String() != moved.Address {
				t.Fatalf("managed addresses: %v", moved.ManagedAddresses)
			}
		})
	}
}

func TestLeaseChangeReportsAFailedDeleteOfTheOldAddress(t *testing.T) {
	t.Parallel()
	for name, borrowed := range map[string]bool{"owned link": false, "borrowed link": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, ops, previous, moved := movedLeaseFixture(t, borrowed)
			ops.deleteAddress = failingAddressDeletion
			err := applyLeaseChange(&moved, previous, LeaseRouting{Policy: config.RoutesAllowDefault}, ops)
			if !errors.Is(err, errInjectedNetlink) || !strings.Contains(err.Error(), "retire previous DHCP address") {
				t.Fatalf("failed delete of the old address: %v", err)
			}
		})
	}
}

func resetLeaseFixture(t *testing.T) (*leaseFixture, leaseOperations) {
	t.Helper()
	route, err := dhcpRoute(52, "213.75.112.0/21", "192.0.2.1", 252)
	if err != nil {
		t.Fatal(err)
	}
	address, _, err := leaseAddress(testLease())
	if err != nil {
		t.Fatal(err)
	}
	fixture := &leaseFixture{routes: []netlink.Route{route}, addresses: []netlink.Addr{uplinkAddress(), *address}}

	return fixture, fixture.ops()
}

func TestResetLeaseTreatsRoutesAndAddressesTheKernelAlreadyRemovedAsRemoved(t *testing.T) {
	t.Parallel()
	fixture, ops := resetLeaseFixture(t)
	ops.deleteRoute = fixture.deleteRouteAnotherRemoverDeletedFirst
	ops.deleteAddress = fixture.deleteAddressAnotherRemoverDeletedFirst
	if err := resetLease(ownedLink(), ops); err != nil {
		t.Fatalf("reset after the kernel removed the lease state: %v", err)
	}
	if len(fixture.routes) != 0 || len(fixture.addresses) != 0 {
		t.Fatalf("after reset: routes %v, addresses %v", describeRoutes(fixture.routes), fixture.addresses)
	}
}

func TestResetLeaseReportsAFailedDelete(t *testing.T) {
	t.Parallel()
	for name, operation := range map[string]string{"route": "remove DHCP route", "address": "remove address"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, ops := resetLeaseFixture(t)
			if name == "route" {
				ops.deleteRoute = failingRouteDeletion
			} else {
				ops.deleteAddress = failingAddressDeletion
			}
			err := resetLease(ownedLink(), ops)
			if !errors.Is(err, errInjectedNetlink) || !strings.Contains(err.Error(), operation) {
				t.Fatalf("failed %s delete during reset: %v", name, err)
			}
		})
	}
}

// A kernel listing of a lease route with its carrier state flags matches the
// lease route. A route to the same destination through another gateway
// leaves the lease route missing.
func TestMissingLeaseRoutesMatchesTheKernelListingOfTheHooksRoutes(t *testing.T) {
	t.Parallel()
	provider, err := dhcpRoute(7, "213.75.112.0/21", "10.207.96.1", 1007)
	if err != nil {
		t.Fatal(err)
	}
	onLink, err := dhcpRoute(7, "10.207.96.0/20", "", 1007)
	if err != nil {
		t.Fatal(err)
	}
	listed := provider
	listed.Flags = unix.RTNH_F_LINKDOWN
	listed.Family = netlink.FAMILY_V4
	listed.Type = unix.RTN_UNICAST
	listed.Gw = net.ParseIP("10.207.96.1")
	if missing := MissingLeaseRoutes([]netlink.Route{onLink, listed}, []netlink.Route{provider, onLink}); len(missing) != 0 {
		t.Fatalf("listed routes reported missing: %v", missing)
	}
	elsewhere := provider
	elsewhere.Gw = net.ParseIP("10.207.96.2").To4()
	missing := MissingLeaseRoutes([]netlink.Route{onLink, elsewhere}, []netlink.Route{provider, onLink})
	if len(missing) != 1 || !missing[0].Gw.Equal(provider.Gw) {
		t.Fatalf("missing = %v, want the route via %s", missing, provider.Gw)
	}
	if missing := MissingLeaseRoutes(nil, nil); len(missing) != 0 {
		t.Fatalf("a lease without routes reported %v", missing)
	}
}
