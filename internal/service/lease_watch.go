package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/vishvananda/netlink"
)

// dhcpRecoveryTimeout is how long the IPTV interface may stay without its
// lease address before the run is declared failed; udhcpc completes two
// discovery rounds well inside it.
const dhcpRecoveryTimeout = 2 * dhcpAcquireTimeout

// leaseRecordPoll is how often the watch reads the hook's lease record. A
// renewal that keeps its address changes the record without an address event.
const leaseRecordPoll = time.Second

var errIPTVAddressLost = errors.New("the IPTV interface lost its IPv4 address and the DHCP client did not restore it")

// watchLeaseAddress reports on the returned channel when, for
// dhcpRecoveryTimeout, link carries none of the addresses the DHCP hook
// recorded as its own or the hook failed to apply the last lease.
func watchLeaseAddress(ctx context.Context, link netlink.Link) (<-chan error, error) {
	failures := make(chan error, 1)
	updates := make(chan netlink.AddrUpdate, addressUpdateBuffer)
	options := netlink.AddrSubscribeOptions{ErrorCallback: func(err error) { reportFailure(failures, err) }}
	if err := netlink.AddrSubscribeWithOptions(updates, ctx.Done(), options); err != nil {
		return nil, fmt.Errorf("subscribe to address changes: %w", err)
	}
	remaining := func() (int, error) {
		return leaseAddressesOn(leaseStatePath, func() ([]netlink.Addr, error) {
			addresses, err := netlink.AddrList(link, netlink.FAMILY_V4)
			if err != nil {
				return nil, fmt.Errorf("list IPv4 addresses on %s: %w", link.Attrs().Name, err)
			}

			return addresses, nil
		})
	}
	watch := &leaseAddressWatch{linkIndex: link.Attrs().Index, remaining: remaining, timeout: dhcpRecoveryTimeout, poll: leaseRecordPoll}
	watch.check()
	go watch.run(ctx, updates, failures)

	return failures, nil
}

// leaseAddressesOn counts the addresses the hook's lease record claims that
// the link still carries. Other addresses on a shared uplink do not count. A
// record of a lease the hook failed to apply is errLeaseNotApplied.
func leaseAddressesOn(statePath string, list func() ([]netlink.Addr, error)) (int, error) {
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
	addresses, err := list()
	if err != nil {
		return 0, err
	}
	count := 0
	for _, address := range addresses {
		if slices.ContainsFunc(state.Lease.ManagedAddresses, func(managed netlink.Addr) bool { return managed.IP.Equal(address.IP) }) {
			count++
		}
	}

	return count, nil
}

// leaseAddressWatch times how long the link has been without its lease
// address or with a lease the hook failed to apply. A zero poll reads the
// lease record only on address events and when the timer expires.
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
				if ctx.Err() == nil {
					reportFailure(failures, errAddressSubscriptionClosed)
				}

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

// check reports whether the link holds a lease address. The hook writes its
// lease record after the kernel has announced the address, so a change is
// judged again when the recovery timer expires.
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
	if errors.Is(watch.cause, errLeaseNotApplied) {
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
