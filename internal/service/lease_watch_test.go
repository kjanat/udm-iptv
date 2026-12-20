package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kjanat/udm-iptv/internal/network"
)

const watchTimeout = 20 * time.Millisecond

func addressUpdate(linkIndex int, ip string, added bool) netlink.AddrUpdate {
	return netlink.AddrUpdate{
		LinkAddress: net.IPNet{IP: net.ParseIP(ip), Mask: net.CIDRMask(20, 32)},
		LinkIndex:   linkIndex, NewAddr: added,
	}
}

type addressWatch struct {
	updates  chan netlink.AddrUpdate
	failures chan error
	present  atomic.Int32
	cancel   context.CancelFunc
}

func startAddressWatch(t *testing.T, present int32) *addressWatch {
	t.Helper()
	return startAddressWatchWith(t, present, false)
}

func startAddressWatchWith(t *testing.T, present int32, checked bool) *addressWatch {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	watch := &addressWatch{updates: make(chan netlink.AddrUpdate), failures: make(chan error, 1), cancel: cancel}
	watch.present.Store(present)
	supervisor := &leaseAddressWatch{linkIndex: 7, remaining: func() (int, error) { return int(watch.present.Load()), nil }, timeout: watchTimeout}
	if checked {
		supervisor.check()
	}
	go supervisor.run(ctx, watch.updates, watch.failures)

	return watch
}

func (watch *addressWatch) expectFailure(t *testing.T, want error) {
	t.Helper()
	select {
	case err := <-watch.failures:
		if !errors.Is(err, want) {
			t.Fatalf("failure = %v; want %v", err, want)
		}
	case <-time.After(10 * watchTimeout):
		t.Fatal("address loss was not reported")
	}
}

func (watch *addressWatch) expectQuiet(t *testing.T) {
	t.Helper()
	select {
	case err := <-watch.failures:
		t.Fatalf("unexpected failure: %v", err)
	case <-time.After(3 * watchTimeout):
	}
}

// A lease that is not restored within the recovery window fails the run.
func TestLeaseAddressLossIsReportedAfterTheRecoveryWindow(t *testing.T) {
	t.Parallel()
	watch := startAddressWatch(t, 0)
	watch.updates <- addressUpdate(7, "10.207.101.2", false)
	watch.expectFailure(t, errIPTVAddressLost)
}

// A deconfig followed by a fresh bound within the window is a renewal, and a
// rebind installs the new address before the old one goes.
func TestLeaseAddressRecoveryWithinTheWindowIsNotAFailure(t *testing.T) {
	t.Parallel()
	watch := startAddressWatch(t, 0)
	watch.updates <- addressUpdate(7, "10.207.101.2", false)
	watch.present.Store(1)
	watch.updates <- addressUpdate(7, "10.207.101.3", true)
	watch.expectQuiet(t)

	rebind := startAddressWatch(t, 1)
	rebind.updates <- addressUpdate(7, "10.207.101.2", false)
	rebind.expectQuiet(t)
}

// The hook records its lease after the kernel announces the address, so an
// address that arrives before the record is judged again when the timer
// expires.
func TestLeaseAddressRecordedAfterTheKernelEventIsNotAFailure(t *testing.T) {
	t.Parallel()
	watch := startAddressWatch(t, 0)
	watch.updates <- addressUpdate(7, "10.207.101.2", false)
	watch.updates <- addressUpdate(7, "10.207.101.3", true)
	watch.present.Store(1)
	watch.expectQuiet(t)
}

// An address another owner adds to a shared uplink is not the lease.
func TestLeaseAddressWatchIgnoresForeignAddresses(t *testing.T) {
	t.Parallel()
	watch := startAddressWatch(t, 0)
	watch.updates <- addressUpdate(7, "10.207.101.2", false)
	watch.updates <- addressUpdate(7, "192.0.2.10", true)
	watch.expectFailure(t, errIPTVAddressLost)
}

// Other links and IPv6 addresses do not concern the lease.
func TestLeaseAddressWatchIgnoresOtherLinksAndFamilies(t *testing.T) {
	t.Parallel()
	watch := startAddressWatch(t, 0)
	watch.updates <- addressUpdate(8, "10.207.101.2", false)
	watch.updates <- netlink.AddrUpdate{LinkAddress: net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)}, LinkIndex: 7}
	watch.expectQuiet(t)
}

func TestLeaseAddressWatchStopsWithTheRun(t *testing.T) {
	t.Parallel()
	watch := startAddressWatch(t, 0)
	watch.updates <- addressUpdate(7, "10.207.101.2", false)
	watch.cancel()
	watch.expectQuiet(t)
	closed := startAddressWatch(t, 0)
	close(closed.updates)
	closed.expectFailure(t, errAddressSubscriptionClosed)
}

// A deletion that happened before the subscription is never delivered, so
// the watch checks the link once when it starts.
func TestLeaseAddressWatchChecksTheLinkAtStart(t *testing.T) {
	t.Parallel()
	bare := startAddressWatchWith(t, 0, true)
	bare.expectFailure(t, errIPTVAddressLost)
	held := startAddressWatchWith(t, 1, true)
	held.expectQuiet(t)
	restored := startAddressWatchWith(t, 0, true)
	restored.present.Store(1)
	restored.updates <- addressUpdate(7, "10.207.101.2", true)
	restored.expectQuiet(t)
}

var errInjectedRouteReplace = errors.New("apply DHCP route 213.75.112.0/21: no such process")

// startRecordWatch watches a link with its lease address in place. The
// returned flag sets whether the hook failed to apply the lease.
func startRecordWatch(t *testing.T) (*addressWatch, *atomic.Bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	watch := &addressWatch{updates: make(chan netlink.AddrUpdate), failures: make(chan error, 1), cancel: cancel}
	failed := &atomic.Bool{}
	remaining := func() (int, error) {
		if failed.Load() {
			return 0, fmt.Errorf("%w: %w", errLeaseNotApplied, errInjectedRouteReplace)
		}

		return 1, nil
	}
	supervisor := &leaseAddressWatch{linkIndex: 7, remaining: remaining, timeout: watchTimeout, poll: watchTimeout / 4}
	supervisor.check()
	go supervisor.run(ctx, watch.updates, watch.failures)

	return watch, failed
}

// A failed renewal sends no address event. The watch reads the lease file
// and fails the run with the reason from the hook.
func TestLeaseWatchReportsARenewalTheHookFailedToApply(t *testing.T) {
	t.Parallel()
	watch, failed := startRecordWatch(t)
	watch.expectQuiet(t)
	failed.Store(true)
	select {
	case err := <-watch.failures:
		if !errors.Is(err, errLeaseNotApplied) || !errors.Is(err, errInjectedRouteReplace) {
			t.Fatalf("failure = %v", err)
		}
	case <-time.After(10 * watchTimeout):
		t.Fatal("the failed renewal was not reported")
	}
}

// A later renewal the hook applied within the recovery window clears the
// failure.
func TestLeaseWatchForgivesAFailedRenewalTheNextRenewalFixes(t *testing.T) {
	t.Parallel()
	watch, failed := startRecordWatch(t)
	failed.Store(true)
	time.Sleep(watchTimeout / 4)
	failed.Store(false)
	watch.expectQuiet(t)
}

// hookDrivenLeaseLink stands in for the link and the lease file the DHCP
// hook changes. Each address change sends the kernel's address event.
type hookDrivenLeaseLink struct {
	path      string
	addresses atomic.Pointer[[]netlink.Addr]
	watch     *addressWatch
}

func startHookDrivenLeaseWatch(t *testing.T, held string) *hookDrivenLeaseLink {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	link := &hookDrivenLeaseLink{
		path:  filepath.Join(t.TempDir(), "lease.json"),
		watch: &addressWatch{updates: make(chan netlink.AddrUpdate), failures: make(chan error, 1), cancel: cancel},
	}
	link.addresses.Store(&[]netlink.Addr{mustParseLeaseAddress(t, held)})
	link.recordAppliedLease(t, "bound", held)
	remaining := func() (int, error) {
		return leaseAddressesHeldWithEveryLeaseRoute(link.path, linkCarrying(*link.addresses.Load(), nil))
	}
	supervisor := &leaseAddressWatch{linkIndex: 7, remaining: remaining, timeout: watchTimeout, poll: watchTimeout / 4}
	supervisor.check()
	go supervisor.run(ctx, link.watch.updates, link.watch.failures)

	return link
}

func mustParseLeaseAddress(t *testing.T, address string) netlink.Addr {
	t.Helper()
	parsed, err := netlink.ParseAddr(address)
	if err != nil {
		t.Fatal(err)
	}

	return *parsed
}

func (link *hookDrivenLeaseLink) addAddress(t *testing.T, address string) {
	t.Helper()
	added := mustParseLeaseAddress(t, address)
	link.addresses.Store(new(append(slices.Clone(*link.addresses.Load()), added)))
	link.watch.updates <- addressUpdate(7, added.IP.String(), true)
}

func (link *hookDrivenLeaseLink) removeAddress(t *testing.T, address string) {
	t.Helper()
	removed := mustParseLeaseAddress(t, address)
	link.addresses.Store(new(slices.DeleteFunc(slices.Clone(*link.addresses.Load()), func(held netlink.Addr) bool { return held.IP.Equal(removed.IP) })))
	link.watch.updates <- addressUpdate(7, removed.IP.String(), false)
}

func (link *hookDrivenLeaseLink) recordAppliedLease(t *testing.T, action, address string) {
	t.Helper()
	lease := network.Lease{Action: action, Interface: "iptv", ManagedAddresses: []netlink.Addr{mustParseLeaseAddress(t, address)}}
	if err := writeLeaseState(link.path, lease, "run", nil); err != nil {
		t.Fatal(err)
	}
}

func (link *hookDrivenLeaseLink) forgetTheReleasedLease(t *testing.T) {
	t.Helper()
	if err := os.Remove(link.path); err != nil {
		t.Fatal(err)
	}
}

// When udhcpc rebinds, the hook runs deconfig and then bound. When it renews
// onto a new address, the hook adds the new address and then retires the old
// one. The hook rewrites the lease file after each address change, and the
// watch sees the lease again within the recovery window.
func TestLeaseWatchOutlivesTheHooksOwnRebindAndRenewalSequences(t *testing.T) {
	t.Parallel()
	rebind := startHookDrivenLeaseWatch(t, "10.207.101.2/20")
	rebind.removeAddress(t, "10.207.101.2/20")
	rebind.forgetTheReleasedLease(t)
	rebind.addAddress(t, "10.207.101.3/20")
	rebind.recordAppliedLease(t, "bound", "10.207.101.3/20")
	rebind.watch.expectQuiet(t)

	renewal := startHookDrivenLeaseWatch(t, "10.207.101.2/20")
	renewal.addAddress(t, "10.207.101.3/20")
	renewal.removeAddress(t, "10.207.101.2/20")
	renewal.recordAppliedLease(t, "renew", "10.207.101.3/20")
	renewal.watch.expectQuiet(t)
}

// A deconfig without a bound inside the recovery window is a real loss.
func TestLeaseWatchEndsTheRunWhenNoBoundFollowsTheDeconfig(t *testing.T) {
	t.Parallel()
	released := startHookDrivenLeaseWatch(t, "10.207.101.2/20")
	released.removeAddress(t, "10.207.101.2/20")
	released.forgetTheReleasedLease(t)
	released.watch.expectFailure(t, errIPTVAddressLost)
}

func linkCarrying(addresses []netlink.Addr, routes []netlink.Route) leaseLinkState {
	return leaseLinkState{
		addresses: func() ([]netlink.Addr, error) { return addresses, nil },
		routes:    func() ([]netlink.Route, error) { return routes, nil },
	}
}

func TestLeaseAddressesHeldWithEveryLeaseRouteCountsOnlyTheHooksAddresses(t *testing.T) {
	t.Parallel()
	lease := mustParseLeaseAddress(t, "10.207.101.2/20")
	firmware := mustParseLeaseAddress(t, "192.0.2.10/24")
	path := filepath.Join(t.TempDir(), "lease.json")
	if count, err := leaseAddressesHeldWithEveryLeaseRoute(path, linkCarrying([]netlink.Addr{lease, firmware}, nil)); err != nil || count != 0 {
		t.Fatalf("without a lease record: %d, %v", count, err)
	}
	record := network.Lease{Action: "bound", Interface: "eth8", ManagedAddresses: []netlink.Addr{lease}}
	if err := writeLeaseState(path, record, "run", nil); err != nil {
		t.Fatal(err)
	}
	if count, err := leaseAddressesHeldWithEveryLeaseRoute(path, linkCarrying([]netlink.Addr{firmware}, nil)); err != nil || count != 0 {
		t.Fatalf("firmware address only: %d, %v", count, err)
	}
	if count, err := leaseAddressesHeldWithEveryLeaseRoute(path, linkCarrying([]netlink.Addr{firmware, lease}, nil)); err != nil || count != 1 {
		t.Fatalf("firmware and lease addresses: %d, %v", count, err)
	}
	unlistable := leaseLinkState{addresses: func() ([]netlink.Addr, error) { return nil, os.ErrPermission }}
	if _, err := leaseAddressesHeldWithEveryLeaseRoute(path, unlistable); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("listing failure lost: %v", err)
	}
}

// After a renewal with failed routes, the lease address stays on the link.
// The lease file then makes the count fail with errLeaseNotApplied.
func TestLeaseAddressesHeldWithEveryLeaseRouteRejectsALeaseTheHookFailedToApply(t *testing.T) {
	t.Parallel()
	lease := mustParseLeaseAddress(t, "10.207.101.2/20")
	path := filepath.Join(t.TempDir(), "lease.json")
	record := network.Lease{Action: "renew", Interface: "eth8", ManagedAddresses: []netlink.Addr{lease}}
	if err := writeLeaseState(path, record, "run", errInjectedRouteReplace); err != nil {
		t.Fatal(err)
	}
	count, err := leaseAddressesHeldWithEveryLeaseRoute(path, linkCarrying([]netlink.Addr{lease}, nil))
	if !errors.Is(err, errLeaseNotApplied) || !strings.Contains(err.Error(), errInjectedRouteReplace.Error()) || count != 0 {
		t.Fatalf("failed renewal counted %d addresses: %v", count, err)
	}
}

func leaseRouteVia(destination, gateway string) netlink.Route {
	_, prefix, _ := net.ParseCIDR(destination)

	return netlink.Route{LinkIndex: 7, Dst: prefix, Gw: net.ParseIP(gateway).To4(), Protocol: unix.RTPROT_DHCP, Priority: 1007, Table: unix.RT_TABLE_MAIN}
}

// A link taken down and up again holds its addresses and loses its routes.
// A lease address without a route the hook installed fails the check.
func TestLeaseAddressesHeldWithEveryLeaseRouteRejectsALeaseAddressWithoutItsRoute(t *testing.T) {
	t.Parallel()
	lease := mustParseLeaseAddress(t, "10.207.101.2/20")
	provider := leaseRouteVia("213.75.112.0/21", "10.207.96.1")
	path := filepath.Join(t.TempDir(), "lease.json")
	record := network.Lease{Action: "bound", Interface: "eth8", ManagedAddresses: []netlink.Addr{lease}, ManagedRoutes: []netlink.Route{provider}}
	if err := writeLeaseState(path, record, "run", nil); err != nil {
		t.Fatal(err)
	}
	if count, err := leaseAddressesHeldWithEveryLeaseRoute(path, linkCarrying([]netlink.Addr{lease}, []netlink.Route{provider})); err != nil || count != 1 {
		t.Fatalf("lease address with its route: %d, %v", count, err)
	}
	other := leaseRouteVia("213.75.112.0/21", "10.207.96.2")
	count, err := leaseAddressesHeldWithEveryLeaseRoute(path, linkCarrying([]netlink.Addr{lease}, []netlink.Route{other}))
	if !errors.Is(err, errIPTVLeaseRouteLost) || !strings.Contains(err.Error(), "213.75.112.0/21") || count != 0 {
		t.Fatalf("lease address without its route: %d, %v", count, err)
	}
	unlistable := leaseLinkState{
		addresses: func() ([]netlink.Addr, error) { return []netlink.Addr{lease}, nil },
		routes:    func() ([]netlink.Route, error) { return nil, os.ErrPermission },
	}
	if _, err := leaseAddressesHeldWithEveryLeaseRoute(path, unlistable); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("route listing failure lost: %v", err)
	}
	withoutTheAddress := leaseLinkState{
		addresses: func() ([]netlink.Addr, error) { return nil, nil },
		routes:    func() ([]netlink.Route, error) { return nil, os.ErrPermission },
	}
	if count, err := leaseAddressesHeldWithEveryLeaseRoute(path, withoutTheAddress); err != nil || count != 0 {
		t.Fatalf("a link without the lease address listed its routes: %d, %v", count, err)
	}
}

// The run ends with the reason from the last failed check of the lease: a
// lost route or an unreadable lease file.
func TestLeaseWatchEndsTheRunWithTheReasonItLastFailedToFindTheLease(t *testing.T) {
	t.Parallel()
	for _, cause := range []error{fmt.Errorf("%w: [213.75.112.0/21]", errIPTVLeaseRouteLost), os.ErrPermission} {
		t.Run(cause.Error(), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			failures := make(chan error, 1)
			supervisor := &leaseAddressWatch{linkIndex: 7, remaining: func() (int, error) { return 0, cause }, timeout: watchTimeout}
			supervisor.check()
			go supervisor.run(ctx, make(chan netlink.AddrUpdate), failures)
			select {
			case err := <-failures:
				if !errors.Is(err, cause) || errors.Is(err, errIPTVAddressLost) {
					t.Fatalf("failure = %v; want %v", err, cause)
				}
			case <-time.After(10 * watchTimeout):
				t.Fatal("the missing lease was not reported")
			}
		})
	}
}
