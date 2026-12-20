package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/vishvananda/netlink"

	"github.com/kjanat/udm-iptv/internal/network"
)

// dhcpRecoveryTimeout is how long the IPTV interface may stay without its
// lease address or a lease route before the run fails. udhcpc completes two
// discovery rounds well inside it.
const dhcpRecoveryTimeout = 2 * dhcpAcquireTimeout

// leaseRecordPoll is how often the watch reads lease.json. A renewal with an
// unchanged address rewrites lease.json and sends no address event.
const leaseRecordPoll = time.Second

var (
	errIPTVAddressLost    = errors.New("the IPTV interface lost its IPv4 address and the DHCP client did not restore it")
	errIPTVLeaseRouteLost = errors.New("the IPTV interface lost a route of its DHCP lease and the DHCP client did not restore it")
)

// watchLeaseAddress reports on the returned channel when, for
// dhcpRecoveryTimeout, link carries none of the hook's addresses in
// lease.json, lacks a route of that lease, or lease.json says the hook failed
// to apply the last lease.
func watchLeaseAddress(ctx context.Context, subscribe netlinkAddressSubscriber, link netlink.Link) (<-chan error, error) {
	remaining := leaseAddressesOnTheKernelLink(leaseStatePath, link)
	watch := &leaseAddressWatch{linkIndex: link.Attrs().Index, remaining: remaining, timeout: dhcpRecoveryTimeout, poll: leaseRecordPoll}

	return subscribeToAddressChangesThrough(ctx, subscribe, func(updates <-chan netlink.AddrUpdate, failures chan<- error) {
		watch.check()
		watch.run(ctx, updates, failures)
	})
}

type leaseLinkState struct {
	addresses func() ([]netlink.Addr, error)
	routes    func() ([]netlink.Route, error)
}

func leaseAddressesOnTheKernelLink(statePath string, link netlink.Link) func() (int, error) {
	name := link.Attrs().Name
	state := leaseLinkState{
		addresses: func() ([]netlink.Addr, error) {
			addresses, err := netlink.AddrList(link, netlink.FAMILY_V4)
			if err != nil {
				return nil, fmt.Errorf("list IPv4 addresses on %s: %w", name, err)
			}

			return addresses, nil
		},
		routes: func() ([]netlink.Route, error) {
			routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{LinkIndex: link.Attrs().Index}, netlink.RT_FILTER_OIF)
			if err != nil {
				return nil, fmt.Errorf("list IPv4 routes on %s: %w", name, err)
			}

			return routes, nil
		},
	}

	return func() (int, error) { return leaseAddressesHeldWithEveryLeaseRoute(statePath, state) }
}

// leaseAddressesHeldWithEveryLeaseRoute counts the hook's addresses in the
// lease file at statePath that the link still carries. Other addresses on a
// shared uplink do not count. It returns errLeaseNotApplied when the hook
// failed to apply the lease in the file, and errIPTVLeaseRouteLost when the
// link carries a lease address without a route of the lease.
func leaseAddressesHeldWithEveryLeaseRoute(statePath string, link leaseLinkState) (int, error) {
	state, err := readLeaseState(statePath)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !state.Applied {
		return 0, fmt.Errorf("%w: %s", errLeaseNotApplied, state.Failure)
	}
	addresses, err := link.addresses()
	if err != nil {
		return 0, err
	}
	count := 0
	for _, address := range addresses {
		if slices.ContainsFunc(state.Lease.ManagedAddresses, func(managed netlink.Addr) bool { return managed.IP.Equal(address.IP) }) {
			count++
		}
	}
	if count == 0 {
		return 0, nil
	}
	if err := requireEveryLeaseRoute(link, state.Lease.ManagedRoutes); err != nil {
		return 0, err
	}

	return count, nil
}

func requireEveryLeaseRoute(link leaseLinkState, managed []netlink.Route) error {
	if len(managed) == 0 {
		return nil
	}
	routes, err := link.routes()
	if err != nil {
		return err
	}
	if missing := network.MissingLeaseRoutes(routes, managed); len(missing) > 0 {
		return fmt.Errorf("%w: %v", errIPTVLeaseRouteLost, missing)
	}

	return nil
}

// leaseAddressWatch times how long the link has been without its lease
// address or a lease route, or with an unapplied lease. With a zero poll,
// the watch reads the lease file only on address events and when the timer
// expires.
type leaseAddressWatch struct {
	linkIndex int
	remaining func() (int, error)
	timeout   time.Duration
	poll      time.Duration
	lost      *time.Timer
	cause     error
}

func (watch *leaseAddressWatch) run(ctx context.Context, updates <-chan netlink.AddrUpdate, failures chan<- error) {
	defer watch.restored()
	var poll <-chan time.Time
	if watch.poll > 0 {
		ticker := time.NewTicker(watch.poll)
		defer ticker.Stop()
		poll = ticker.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-poll:
			watch.check()
		case <-watch.expired():
			watch.lost = nil
			if watch.check() {
				continue
			}
			reportFailure(failures, watch.failure())

			return
		case update, ok := <-updates:
			if !ok {
				reportSubscriptionClosedUnlessContextEnded(ctx, failures, errAddressSubscriptionClosed)

				return
			}
			watch.observe(update)
		}
	}
}

func (watch *leaseAddressWatch) expired() <-chan time.Time {
	if watch.lost == nil {
		return nil
	}

	return watch.lost.C
}

func (watch *leaseAddressWatch) observe(update netlink.AddrUpdate) {
	if update.LinkIndex != watch.linkIndex || update.LinkAddress.IP.To4() == nil {
		return
	}
	watch.check()
}

// check reports whether the link holds a lease address and every lease
// route. The hook writes the lease file after the kernel announces the
// address, and the watch judges a change again when the recovery timer
// expires.
func (watch *leaseAddressWatch) check() bool {
	count, err := watch.remaining()
	watch.cause = err
	if err == nil && count > 0 {
		watch.restored()

		return true
	}
	watch.arm()

	return false
}

func (watch *leaseAddressWatch) failure() error {
	if watch.cause != nil {
		return watch.cause
	}

	return errIPTVAddressLost
}

func (watch *leaseAddressWatch) arm() {
	if watch.lost == nil {
		watch.lost = time.NewTimer(watch.timeout)
	}
}

func (watch *leaseAddressWatch) restored() {
	if watch.lost != nil {
		watch.lost.Stop()
		watch.lost = nil
	}
}
