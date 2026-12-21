package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/mroute"
	"github.com/kjanat/udm-iptv/internal/network"
)

var errStopFailed = errors.New("stop failed")

func TestProxyConfigurationKeepsNATOutOfImproxy(t *testing.T) {
	t.Parallel()
	value := config.Default()
	value.WAN.NATDestinations = []string{"213.75.0.0/16"}
	value.Proxy.SourceRanges = []string{"198.51.100.0/24"}
	output, err := renderProxyConfig(value)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output, "213.75.0.0/16") || strings.Contains(output, "198.51.100.0/24") {
		t.Fatalf("improxy config contains source or NAT ranges:\n%s", output)
	}
}

func TestStaticAddressDeletionRecognition(t *testing.T) {
	t.Parallel()
	deleted := netlink.AddrUpdate{
		LinkAddress: net.IPNet{IP: net.ParseIP("10.20.30.1"), Mask: net.CIDRMask(24, 32)},
		LinkIndex:   8,
	}
	prefix := netip.MustParsePrefix("10.20.30.1/24")
	if !staticAddressDeleted(prefix, 8, deleted) {
		t.Fatal("configured static address deletion was not recognized")
	}
	for name, update := range map[string]netlink.AddrUpdate{
		"addition":      {LinkAddress: deleted.LinkAddress, LinkIndex: 8, NewAddr: true},
		"other link":    {LinkAddress: deleted.LinkAddress, LinkIndex: 9},
		"other address": {LinkAddress: net.IPNet{IP: net.ParseIP("10.20.30.2"), Mask: net.CIDRMask(24, 32)}, LinkIndex: 8},
		"other prefix":  {LinkAddress: net.IPNet{IP: net.ParseIP("10.20.30.1"), Mask: net.CIDRMask(32, 32)}, LinkIndex: 8},
	} {
		if staticAddressDeleted(prefix, 8, update) {
			t.Errorf("%s was treated as the configured address deletion", name)
		}
	}
	if staticAddressDeleted(netip.Prefix{}, 8, deleted) {
		t.Fatal("existing addressing was treated as a static address deletion")
	}
}

func TestStaticNetworkRestorationReportsAClosedSubscriptionOnlyWhileRunning(t *testing.T) {
	t.Parallel()
	closedAddresses := make(chan netlink.AddrUpdate)
	close(closedAddresses)
	closedLinks := make(chan netlink.LinkUpdate)
	close(closedLinks)
	for name, test := range map[string]struct {
		changes staticNetworkChanges
		want    error
	}{
		"address": {staticNetworkChanges{addresses: closedAddresses}, errAddressSubscriptionClosed},
		"link":    {staticNetworkChanges{links: closedLinks}, errLinkSubscriptionClosed},
	} {
		failures := make(chan error, 1)
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		(&Daemon{StateDir: t.TempDir()}).restoreStaticNetwork(ended, config.Config{}, config.Addressing{}, claimedNetwork{}, test.changes, failures)
		select {
		case err := <-failures:
			t.Errorf("%s: failure after the context ended: %v", name, err)
		default:
		}
		(&Daemon{StateDir: t.TempDir()}).restoreStaticNetwork(t.Context(), config.Config{}, config.Addressing{}, claimedNetwork{}, test.changes, failures)
		select {
		case err := <-failures:
			if !errors.Is(err, test.want) {
				t.Errorf("%s: failure = %v, want %v", name, err, test.want)
			}
		default:
			t.Errorf("a closed %s subscription reported no failure", name)
		}
	}
}

func syntheticLinkUpdate(messageType uint16, index int, flags net.Flags) netlink.LinkUpdate {
	return netlink.LinkUpdate{Header: unix.NlMsghdr{Type: messageType}, Link: &netlink.Device{Index: index, Flags: flags}}
}

func TestStaticRouteReapplicationFollowsTheLinkComingUp(t *testing.T) {
	t.Parallel()
	link := &netlink.Dummy{Index: 8}
	value := config.Config{WAN: config.WAN{StaticRoutes: []string{"198.51.100.0/24"}}}
	withoutRoutes := value
	withoutRoutes.WAN.StaticRoutes = nil
	for name, test := range map[string]struct {
		value  config.Config
		update netlink.LinkUpdate
		want   bool
	}{
		"link up":            {value, syntheticLinkUpdate(unix.RTM_NEWLINK, 8, net.FlagUp), true},
		"link up, carrier":   {value, syntheticLinkUpdate(unix.RTM_NEWLINK, 8, net.FlagUp|net.FlagRunning), true},
		"link up, no routes": {withoutRoutes, syntheticLinkUpdate(unix.RTM_NEWLINK, 8, net.FlagUp), false},
		"link down":          {value, syntheticLinkUpdate(unix.RTM_NEWLINK, 8, 0), false},
		"other link up":      {value, syntheticLinkUpdate(unix.RTM_NEWLINK, 9, net.FlagUp), false},
		"link deleted":       {value, syntheticLinkUpdate(unix.RTM_DELLINK, 8, net.FlagUp), false},
	} {
		if got := staticRouteReapplicationAfterTheLinkComesUp(test.value, link, false, test.update) != nil; got != test.want {
			t.Errorf("%s: reapplies %t, want %t", name, got, test.want)
		}
	}
}

// linkReaderShapedLikeNetlinkV131 copies the send and close order of vishvananda/netlink v1.3.1 linkSubscribeAt.
func linkReaderShapedLikeNetlinkV131(pending netlink.LinkUpdate, count int, exited chan<- struct{}) netlinkLinkSubscriber {
	return func(updates chan<- netlink.LinkUpdate, done <-chan struct{}, options netlink.LinkSubscribeOptions) error {
		go func() {
			defer close(exited)
			defer close(updates)
			for range count {
				updates <- pending
			}
			<-done
			options.ErrorCallback(errInjectedAddressReceive)
		}()

		return nil
	}
}

func TestStaticReconcilerStopsTheLinkReaderBlockedOnAFullBufferAfterTheRecordIsReleased(t *testing.T) {
	t.Parallel()
	link := &netlink.Dummy{Index: 8}
	value := config.Config{WAN: config.WAN{StaticRoutes: []string{"198.51.100.0/24"}}}
	record, err := loadStaticRecord(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := record.release(func(*network.StaticOwnership) error { return nil }); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	addressReaderExited := make(chan struct{})
	subscribers := staticNetworkSubscribers{
		addresses: readerShapedLikeNetlinkV131(0, addressReaderExited),
		links:     linkReaderShapedLikeNetlinkV131(syntheticLinkUpdate(unix.RTM_NEWLINK, 8, net.FlagUp), 4*linkUpdateBuffer, exited),
	}
	if _, err := (&Daemon{StateDir: t.TempDir()}).startStaticReconcilerThrough(t.Context(), subscribers, value, config.Addressing{}, claimedNetwork{link: link, static: record}); err != nil {
		t.Fatal(err)
	}
	for name, reader := range map[string]<-chan struct{}{"link": exited, "address": addressReaderExited} {
		select {
		case <-reader:
		case <-time.After(time.Second):
			t.Fatalf("the netlink %s reader outlived the reconciler of a released static network", name)
		}
	}
}

func TestStaticReconcilerRefusedLinkSubscriptionStopsTheAddressReader(t *testing.T) {
	t.Parallel()
	addressReaderExited := make(chan struct{})
	refusingLinkSubscriber := func(chan<- netlink.LinkUpdate, <-chan struct{}, netlink.LinkSubscribeOptions) error {
		return errInjectedAddressSubscription
	}
	subscribers := staticNetworkSubscribers{addresses: readerShapedLikeNetlinkV131(0, addressReaderExited), links: refusingLinkSubscriber}
	failures, err := (&Daemon{StateDir: t.TempDir()}).startStaticReconcilerThrough(t.Context(), subscribers, config.Config{}, config.Addressing{}, claimedNetwork{})
	if !errors.Is(err, errInjectedAddressSubscription) || failures != nil {
		t.Fatalf("reconciler = (%v, %v), want (nil, %v)", failures, err, errInjectedAddressSubscription)
	}
	select {
	case <-addressReaderExited:
	case <-time.After(time.Second):
		t.Fatal("a refused link subscription left the address reader running")
	}
}

func TestStaticReconcilerRefusedAddressSubscriptionOpensNoLinkReader(t *testing.T) {
	t.Parallel()
	refusingAddressSubscriber := func(chan<- netlink.AddrUpdate, <-chan struct{}, netlink.AddrSubscribeOptions) error {
		return errInjectedAddressSubscription
	}
	linkSubscribed := false
	linkSubscriber := func(chan<- netlink.LinkUpdate, <-chan struct{}, netlink.LinkSubscribeOptions) error {
		linkSubscribed = true

		return nil
	}
	subscribers := staticNetworkSubscribers{addresses: refusingAddressSubscriber, links: linkSubscriber}
	failures, err := (&Daemon{StateDir: t.TempDir()}).startStaticReconcilerThrough(t.Context(), subscribers, config.Config{}, config.Addressing{}, claimedNetwork{})
	if !errors.Is(err, errInjectedAddressSubscription) || failures != nil {
		t.Fatalf("reconciler = (%v, %v), want (nil, %v)", failures, err, errInjectedAddressSubscription)
	}
	if linkSubscribed {
		t.Fatal("a refused address subscription opened a link reader")
	}
}

func TestDHCPConnectionStartsNoStaticRouteReconcilerWithoutConfiguredRoutes(t *testing.T) {
	t.Parallel()
	subscribed := false
	subscribers := staticNetworkSubscribers{
		addresses: func(chan<- netlink.AddrUpdate, <-chan struct{}, netlink.AddrSubscribeOptions) error {
			subscribed = true

			return nil
		},
		links: func(chan<- netlink.LinkUpdate, <-chan struct{}, netlink.LinkSubscribeOptions) error {
			subscribed = true

			return nil
		},
	}
	failures, stop, err := (&Daemon{StateDir: t.TempDir()}).startTheStaticRouteReconcilerOfADHCPConnection(t.Context(), subscribers, config.Config{}, config.Addressing{}, claimedNetwork{})
	if err != nil || failures != nil || subscribed {
		t.Fatalf("reconciler without configured routes = (%v, %v), subscribed %t", failures, err, subscribed)
	}
	stop()
}

func TestDHCPConnectionStaticRouteReconcilerReportsARefusedSubscription(t *testing.T) {
	t.Parallel()
	value := config.Config{WAN: config.WAN{StaticRoutes: []string{"198.51.100.0/24"}}}
	subscribers := staticNetworkSubscribers{
		addresses: func(chan<- netlink.AddrUpdate, <-chan struct{}, netlink.AddrSubscribeOptions) error {
			return errInjectedAddressSubscription
		},
	}
	failures, stop, err := (&Daemon{StateDir: t.TempDir()}).startTheStaticRouteReconcilerOfADHCPConnection(t.Context(), subscribers, value, config.Addressing{}, claimedNetwork{})
	if !errors.Is(err, errInjectedAddressSubscription) || failures != nil || stop != nil {
		t.Fatalf("reconciler = (%v, stop set %t, %v), want (nil, false, %v)", failures, stop != nil, err, errInjectedAddressSubscription)
	}
}

func TestDHCPConnectionStaticRouteReconcilerStopsItsReadersWhileTheRunGoesOn(t *testing.T) {
	t.Parallel()
	value := config.Config{WAN: config.WAN{StaticRoutes: []string{"198.51.100.0/24"}}}
	addressReaderExited, linkReaderExited := make(chan struct{}), make(chan struct{})
	subscribers := staticNetworkSubscribers{
		addresses: readerShapedLikeNetlinkV131(4*addressUpdateBuffer, addressReaderExited),
		links:     linkReaderShapedLikeNetlinkV131(syntheticLinkUpdate(unix.RTM_NEWLINK, 9, net.FlagUp), 4*linkUpdateBuffer, linkReaderExited),
	}
	failures, stop, err := (&Daemon{StateDir: t.TempDir()}).startTheStaticRouteReconcilerOfADHCPConnection(t.Context(), subscribers, value, config.Addressing{}, claimedNetwork{link: &netlink.Dummy{Index: 8}})
	if err != nil || failures == nil {
		t.Fatalf("reconciler = (%v, %v)", failures, err)
	}
	stop()
	for name, reader := range map[string]<-chan struct{}{"address": addressReaderExited, "link": linkReaderExited} {
		select {
		case <-reader:
		case <-time.After(time.Second):
			t.Fatalf("the netlink %s reader outlived the stopped reconciler", name)
		}
	}
}

var (
	errInjectedAddressSubscription = errors.New("netlink socket refused")
	errInjectedAddressReceive      = errors.New("receive failed: injected")
)

// readerShapedLikeNetlinkV131 copies the send and close order of vishvananda/netlink v1.3.1 addrSubscribeAt.
func readerShapedLikeNetlinkV131(pending int, exited chan<- struct{}) netlinkAddressSubscriber {
	return func(updates chan<- netlink.AddrUpdate, done <-chan struct{}, options netlink.AddrSubscribeOptions) error {
		go func() {
			defer close(exited)
			defer close(updates)
			for range pending {
				updates <- netlink.AddrUpdate{}
			}
			<-done
			options.ErrorCallback(errInjectedAddressReceive)
		}()

		return nil
	}
}

func TestAddressSubscriptionStopsTheReaderBlockedOnAFullBufferAfterTheConsumerReturns(t *testing.T) {
	t.Parallel()
	exited := make(chan struct{})
	consumerReturned := make(chan struct{})
	_, err := subscribeToAddressChangesThrough(t.Context(), readerShapedLikeNetlinkV131(4*addressUpdateBuffer, exited), func(<-chan netlink.AddrUpdate, chan<- error) {
		close(consumerReturned)
	})
	if err != nil {
		t.Fatal(err)
	}
	<-consumerReturned
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("the netlink reader stayed blocked after the consumer returned")
	}
}

func TestAddressSubscriptionStopsAfterTheReaderClosesTheUpdates(t *testing.T) {
	t.Parallel()
	consumerSawTheClose := make(chan struct{})
	var readerDone <-chan struct{}
	closingReader := func(updates chan<- netlink.AddrUpdate, done <-chan struct{}, _ netlink.AddrSubscribeOptions) error {
		readerDone = done
		close(updates)

		return nil
	}
	_, err := subscribeToAddressChangesThrough(t.Context(), closingReader, func(updates <-chan netlink.AddrUpdate, _ chan<- error) {
		for range updates {
		}
		close(consumerSawTheClose)
	})
	if err != nil {
		t.Fatal(err)
	}
	<-consumerSawTheClose
	select {
	case <-readerDone:
	case <-time.After(time.Second):
		t.Fatal("the reader context stayed open after the consumer returned")
	}
}

func TestAddressSubscriptionForwardsReaderFailuresUntilTheContextEnds(t *testing.T) {
	t.Parallel()
	exited := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failures, err := subscribeToAddressChangesThrough(ctx, readerShapedLikeNetlinkV131(0, exited), func(updates <-chan netlink.AddrUpdate, _ chan<- error) {
		for range updates {
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("the netlink reader outlived the context")
	}
	if err := <-failures; !errors.Is(err, errInjectedAddressReceive) {
		t.Fatalf("failure = %v, want %v", err, errInjectedAddressReceive)
	}
}

func TestAddressSubscriptionFailureStopsTheReaderContextAndSkipsTheConsumer(t *testing.T) {
	t.Parallel()
	var readerDone <-chan struct{}
	refusingSubscriber := func(_ chan<- netlink.AddrUpdate, done <-chan struct{}, _ netlink.AddrSubscribeOptions) error {
		readerDone = done

		return errInjectedAddressSubscription
	}
	consumed := false
	failures, err := subscribeToAddressChangesThrough(t.Context(), refusingSubscriber, func(<-chan netlink.AddrUpdate, chan<- error) {
		consumed = true
	})
	if !errors.Is(err, errInjectedAddressSubscription) || failures != nil {
		t.Fatalf("subscription = (%v, %v), want (nil, %v)", failures, err, errInjectedAddressSubscription)
	}
	select {
	case <-readerDone:
	default:
		t.Fatal("a refused subscription left its reader context open")
	}
	if consumed {
		t.Fatal("a refused subscription ran its consumer")
	}
}

func TestParseUintHandlesSystemdRestartCounter(t *testing.T) {
	t.Parallel()
	if got := ParseCounter(uint32(7)); got != 7 {
		t.Fatalf("ParseCounter(uint32(7)) = %d", got)
	}
}

func TestNoSuchUnitRecognition(t *testing.T) {
	t.Parallel()
	err := dbus.NewError("org.freedesktop.systemd1.NoSuchUnit", []any{"missing"})
	if !NoSuchUnit(err) {
		t.Fatal("systemd NoSuchUnit error was not recognized")
	}
	if NoSuchUnit(errStopFailed) {
		t.Fatal("ordinary stop failure was treated as a missing unit")
	}
}

// improxy's MLD support is compiled in; the configuration decides whether it
// forwards IPv6 multicast.
func TestProxyConfigurationCarriesTheMLDChoice(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		version int
		want    string
	}{
		"off":   {version: 0, want: "mld disable"},
		"MLDv1": {version: 1, want: "mld enable version 1"},
		"MLDv2": {version: config.MaxMLDVersion, want: "mld enable version 2"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			value := config.DefaultKPN()
			value.WAN.Interface = "eth8"
			value.LAN.Interfaces = []string{"br0"}
			value.Proxy.MLDVersion = test.version
			rendered := renderIMProxyConfig(value, "iptv")
			if !strings.Contains(rendered, test.want+"\n") {
				t.Fatalf("configuration lacks %q:\n%s", test.want, rendered)
			}
		})
	}
}

// systemd's default KillMode signals the whole control group at once, so a
// child can exit before this process has observed its own stop signal.
func TestChildExitDuringShutdownIsNotAFailure(t *testing.T) {
	t.Parallel()
	for name, stop := range map[string]func(context.Context, supervised) error{
		"proxy": func(ctx context.Context, sources supervised) error { return sources.proxyStopped(ctx) },
		"dhcp":  func(ctx context.Context, sources supervised) error { return sources.dhcpStopped(ctx) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sources := supervised{program: "improxy", proxy: &managedProcess{err: errStopFailed}, dhcp: &managedProcess{err: errStopFailed}}
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(signalGrace/4, cancel)
			if err := stop(ctx, sources); err != nil {
				t.Fatalf("exit just before the stop signal reported as failure: %v", err)
			}
			if err := stop(t.Context(), sources); err == nil || !errors.Is(err, errStopFailed) {
				t.Fatalf("exit without a stop signal not reported: %v", err)
			}
			sources.proxy = &managedProcess{}
			if err := sources.proxyStopped(t.Context()); !errors.Is(err, errProxyExited) {
				t.Fatalf("clean proxy exit without a stop signal: %v", err)
			}
		})
	}
}

var errNetworkLost = errors.New("network lost")

func unregisteredProxyInterfaceConfiguration() config.Config {
	value := config.Default()
	value.WAN.Interface = "udmiptvwan0"
	value.LAN.Interfaces = []string{"udmiptvlan0"}

	return value
}

func TestSupervisedFailureDuringProxyInterfaceWaitReportsItsOwnCause(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		fail func(sources supervised, network chan<- error)
		want error
	}{
		"proxy exit": {
			fail: func(sources supervised, _ chan<- error) {
				sources.proxy.err = errStopFailed
				close(sources.proxy.done)
			},
			want: errStopFailed,
		},
		"DHCP exit": {
			fail: func(sources supervised, _ chan<- error) { close(sources.dhcp.done) },
			want: errProcessExited,
		},
		"network failure": {
			fail: func(_ supervised, network chan<- error) { network <- errNetworkLost },
			want: errNetworkLost,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			network := make(chan error, 1)
			sources := supervised{
				program: "improxy",
				config:  unregisteredProxyInterfaceConfiguration(),
				proxy:   &managedProcess{done: make(chan struct{})},
				dhcp:    &managedProcess{done: make(chan struct{})},
				network: network,
			}
			var output strings.Builder
			application := &Daemon{Err: &output}
			time.AfterFunc(2*signalGrace, func() { test.fail(sources, network) })
			started := time.Now()
			err := application.supervise(t.Context(), sources)
			if !errors.Is(err, test.want) {
				t.Fatalf("supervise = %v, want %v", err, test.want)
			}
			if elapsed := time.Since(started); elapsed >= proxyInterfaceTimeout {
				t.Fatalf("supervise noticed the failure after %s", elapsed)
			}
			if strings.Contains(output.String(), "Proxy interface registration failed") {
				t.Fatalf("supervise blamed the proxy interfaces: %q", output.String())
			}
		})
	}
}

func TestProxyInterfaceWaitOutcomes(t *testing.T) {
	t.Parallel()
	idle := func() supervised {
		return supervised{config: unregisteredProxyInterfaceConfiguration(), proxy: &managedProcess{done: make(chan struct{})}}
	}
	t.Run("registered", func(t *testing.T) {
		t.Parallel()
		calls := 0
		err := (&Daemon{}).waitForProxyInterfaceRegistrationOrSupervisedFailure(t.Context(), idle(), time.Second, func() error {
			calls++
			if calls == 1 {
				return errDownstreamNotReady
			}
			return nil
		})
		if err != nil || calls != 2 {
			t.Fatalf("calls=%d error=%v", calls, err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		var output strings.Builder
		err := (&Daemon{Err: &output}).waitForProxyInterfaceRegistrationOrSupervisedFailure(t.Context(), idle(), time.Millisecond, func() error {
			return errDownstreamNotReady
		})
		if !errors.Is(err, errDownstreamNotReady) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("timeout lost its cause: %v", err)
		}
		if !strings.Contains(output.String(), "Proxy interface registration failed") || !strings.Contains(output.String(), "Kernel multicast interface ") {
			t.Fatalf("timeout logged no kernel multicast tables: %q", output.String())
		}
	})
	t.Run("stopping", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(signalGrace, cancel)
		var output strings.Builder
		err := (&Daemon{Err: &output}).waitForProxyInterfaceRegistrationOrSupervisedFailure(ctx, idle(), time.Minute, func() error {
			return errDownstreamNotReady
		})
		if err != nil || output.Len() != 0 {
			t.Fatalf("stop during the wait reported %v, logged %q", err, output.String())
		}
	})
}

func monitoredProxyInterfaceSources() supervised {
	return supervised{config: unregisteredProxyInterfaceConfiguration(), proxy: &managedProcess{done: make(chan struct{})}}
}

func unreadableProxyInterfaceSample(sample int) error {
	return ProxyInterfaces{
		Expected: []string{"iptv", "br0"},
		IPv4:     mroute.Interfaces{Error: fmt.Sprintf("read net/ip_mr_vif: sample %d failed", sample)},
	}.Check()
}

func TestProxyInterfaceMonitorOutlivesUnreadableSamplesShorterThanTheBound(t *testing.T) {
	t.Parallel()
	for name, unreadable := range map[string]func(sample int) bool{
		"one unreadable sample":                   func(sample int) bool { return sample == 1 },
		"unreadable streaks between good samples": func(sample int) bool { return sample%5 != 0 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var output strings.Builder
			samples := 0
			err := (&Daemon{Err: &output}).monitorProxyInterfacesUntilRegistrationIsLostOrEvidenceStaysUnreadable(ctx, monitoredProxyInterfaceSources(), time.Millisecond, 5, func() error {
				samples++
				if samples == 20 {
					cancel()
				}
				if unreadable(samples) {
					return unreadableProxyInterfaceSample(samples)
				}

				return nil
			})
			if err != nil || samples < 20 {
				t.Fatalf("monitor ended after %d samples: %v", samples, err)
			}
			if output.Len() != 0 {
				t.Fatalf("monitor reported a failure: %q", output.String())
			}
		})
	}
}

func TestProxyInterfaceMonitorFailsWithTheLastCauseWhenEvidenceStaysUnreadable(t *testing.T) {
	t.Parallel()
	var output strings.Builder
	samples := 0
	err := (&Daemon{Err: &output}).monitorProxyInterfacesUntilRegistrationIsLostOrEvidenceStaysUnreadable(t.Context(), monitoredProxyInterfaceSources(), time.Millisecond, 5, func() error {
		samples++

		return unreadableProxyInterfaceSample(samples)
	})
	if samples != 5 {
		t.Fatalf("monitor failed after %d unreadable samples, want 5: %v", samples, err)
	}
	if !errors.Is(err, mroute.ErrTableUnreadable) || !strings.Contains(err.Error(), "sample 5 failed") {
		t.Fatalf("persistent collection failure lost its last cause: %v", err)
	}
	if !strings.Contains(output.String(), "Proxy interface registration failed") || !strings.Contains(output.String(), "Kernel multicast interface ") {
		t.Fatalf("persistent collection failure logged no kernel multicast tables: %q", output.String())
	}
}

func TestProxyInterfaceMonitorFailsAtOnceWhenRegistrationIsLost(t *testing.T) {
	t.Parallel()
	complete := mroute.Interfaces{Names: []string{"br0", "br2", "iptv"}}
	for name, test := range map[string]struct {
		state ProxyInterfaces
		want  string
	}{
		"interface gone": {ProxyInterfaces{IPv4: mroute.Interfaces{Names: []string{"br0", "iptv"}}}, "br2"},
		"IPv6 interface gone beside an unreadable IPv4 table": {
			ProxyInterfaces{IPv4: mroute.Interfaces{Error: "read net/ip_mr_vif: busy"}, IPv6: &mroute.Interfaces{Names: []string{"iptv"}}},
			"IPv6: multicast interface not registered: br0, br2",
		},
		"running configuration differs": {ProxyInterfaces{IPv4: complete, ConfigError: "restart to apply settings"}, "restart to apply settings"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test.state.Expected = []string{"iptv", "br0", "br2"}
			samples := 0
			err := (&Daemon{}).monitorProxyInterfacesUntilRegistrationIsLostOrEvidenceStaysUnreadable(t.Context(), monitoredProxyInterfaceSources(), time.Millisecond, 5, func() error {
				samples++

				return test.state.Check()
			})
			if samples != 1 || err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("samples=%d error=%v, want an immediate failure naming %q", samples, err, test.want)
			}
		})
	}
}

func TestProxyInterfaceMonitorStopDuringUnreadableSamplesIsNotAFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var output strings.Builder
	samples := 0
	err := (&Daemon{Err: &output}).monitorProxyInterfacesUntilRegistrationIsLostOrEvidenceStaysUnreadable(ctx, monitoredProxyInterfaceSources(), time.Millisecond, 1<<20, func() error {
		samples++
		if samples == 3 {
			cancel()
		}

		return unreadableProxyInterfaceSample(samples)
	})
	if err != nil || output.Len() != 0 {
		t.Fatalf("stop after %d unreadable samples reported %v, logged %q", samples, err, output.String())
	}
}

func TestProxyArgumentsKeepImproxyBelowPacketTrace(t *testing.T) {
	t.Parallel()
	value := config.Default()
	value.Proxy.Program = config.ProxyImproxy
	if got := strings.Join(proxyArguments(value), " "); strings.Contains(got, "-d") {
		t.Fatalf("improxy arguments without debug carry a log level: %q", got)
	}
	value.Proxy.Debug = true
	got := strings.Join(proxyArguments(value), " ")
	if !strings.Contains(got, "-d 3 ") {
		t.Fatalf("improxy debug arguments = %q, want -d 3 (INFO)", got)
	}
	for _, trace := range []string{"-d 4", "-d 5"} {
		if strings.Contains(got, trace) {
			t.Fatalf("improxy debug arguments %q enable the per-packet trace", got)
		}
	}
	value.Proxy.Program = config.ProxyIgmpproxy
	if got := strings.Join(proxyArguments(value), " "); !strings.Contains(got, "-n -d -v") {
		t.Fatalf("igmpproxy debug arguments = %q", got)
	}
}

var errNATDelete = errors.New("iptables: Bad rule")

func TestStopReportsNATRulesItCouldNotRemove(t *testing.T) {
	t.Parallel()
	var output strings.Builder
	application := &Daemon{Out: &output}
	removed := []network.NATRule{{Destination: "213.75.0.0/16", Managed: true}}
	err := application.reportNATRelease(t.Context(), removed, errNATDelete)
	if !errors.Is(err, errNATDelete) || !strings.Contains(err.Error(), "remove NAT rules on stop") {
		t.Fatalf("NAT release error = %v", err)
	}
	if !strings.Contains(output.String(), "NAT rule removed: ") {
		t.Fatalf("removed rules not logged: %q", output.String())
	}
	if err := application.reportNATRelease(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
}
