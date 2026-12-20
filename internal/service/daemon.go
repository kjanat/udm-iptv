package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	sdnotify "github.com/coreos/go-systemd/v22/daemon"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/filemode"
	"github.com/kjanat/udm-iptv/internal/network"
	"github.com/kjanat/udm-iptv/internal/proxycheck"
	"github.com/kjanat/udm-iptv/internal/runtimebundle"
	"github.com/kjanat/udm-iptv/internal/telemetry"
)

// Daemon supervises the IPTV network and proxy lifecycle.
type Daemon struct {
	ConfigPath, StateDir string
	Out, Err             io.Writer
	Monitor              *telemetry.Reporter
	Diagnostics          func(context.Context) (json.RawMessage, error)

	// space is started by Run and thins the proxy output while the log
	// partition or the state directory runs short.
	space *spaceGuard
}

const (
	runtimeStatePath = "/run/udm-iptv/state.json"
	proxyConfigPath  = "/run/udm-iptv/proxy.conf"
	// The kernel resets the IPv6 sysctl knobs at boot, and the runtimeDir tmpfs drops this file with them.
	ipv6SysctlBaselineFile = "ipv6-sysctl-baseline.json"
	// A reboot deletes the VLAN, and the runtimeDir tmpfs drops this file with it.
	vlanCreationIntentFile = "vlan-creation-intent.json"
)

const (
	// signalGrace is a short pause after a stop signal before forced cleanup.
	signalGrace = 250 * time.Millisecond
	// addressUpdateBuffer bounds pending static-address change notifications.
	addressUpdateBuffer = 4
	linkUpdateBuffer    = 4
	// dhcpAcquireTimeout allows two complete discovery rounds (9s each),
	// separated by a 2s retry delay, before the 45s systemd startup deadline.
	dhcpAcquireTimeout = 30 * time.Second
	// dhcpLeasePoll is how often acquisition checks the hook's lease record.
	dhcpLeasePoll = 250 * time.Millisecond
	// processWaitDelay bounds a killed process's exit after Wait's pipes close.
	processWaitDelay = 5 * time.Second
)

var (
	errProxyExited               = errors.New("multicast proxy exited unexpectedly")
	errProcessExited             = errors.New("exited unexpectedly")
	errAddressSubscriptionClosed = errors.New("address change subscription closed")
	errLinkSubscriptionClosed    = errors.New("link change subscription closed")
	errDHCPLeaseTimeout          = errors.New("the DHCP hook did not apply a lease within 30 seconds")
	errDHCPHookNotExecutable     = errors.New("the DHCP hook is not an executable file")
)

type dhcpLeaseWaitSchedule struct {
	leaseStatePath string
	acquireTimeout time.Duration
	pollInterval   time.Duration
}

var productionDHCPLeaseWaitSchedule = dhcpLeaseWaitSchedule{
	leaseStatePath: leaseStatePath,
	acquireTimeout: dhcpAcquireTimeout,
	pollInterval:   dhcpLeasePoll,
}

// RuntimeState is the running proxy's identity, read by `udm-iptv status`.
type RuntimeState struct {
	StartedAt time.Time `json:"startedAt"`
	Proxy     string    `json:"proxy"`
	ProxyPID  int       `json:"proxyPID"`
	Target    string    `json:"target"`
}

// Run brings up the IPTV network and multicast proxy, and supervises them
// until the context is cancelled or either exits unexpectedly.
func (application *Daemon) Run(parent context.Context) (result error) {
	_, _ = sdnotify.SdNotify(false, "STATUS=Loading configuration")
	value, addressing, err := startupConfiguration(parent, application.ConfigPath)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(parent, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	application.watchSpace(ctx)
	claimed, releaseNetwork, err := claimNetwork(value)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, releaseNetwork()) }()
	restoreIPv6, err := network.EnableIPv6Multicast(value, filepath.Join(runtimeDir, ipv6SysctlBaselineFile))
	defer func() { result = errors.Join(result, restoreIPv6()) }()
	if err != nil {
		return fmt.Errorf("prepare IPv6 multicast: %w", err)
	}
	defer func() {
		removed, err := network.RemoveNAT(value)
		result = errors.Join(result, application.reportNATRelease(context.WithoutCancel(ctx), removed, err))
	}()
	var dhcp *managedProcess
	defer func() { result = errors.Join(result, dhcp.stop()) }()
	dhcp, networkFailure, err := application.startConnection(ctx, value, addressing, claimed)
	if err != nil {
		return err
	}
	removed, err := network.EnsureNAT(value)
	application.logRemovedNAT(ctx, removed)
	if err != nil {
		return fmt.Errorf("configure IPTV NAT: %w", err)
	}
	if err := writeProxyConfig(value); err != nil {
		return err
	}
	defer removeIgnoringError(proxyConfigPath)
	process, stopProxy, err := application.launchProxy(ctx, value)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, stopProxy()) }()

	return application.supervise(ctx, supervised{
		program: value.Proxy.Program, config: value, proxy: process, dhcp: dhcp, network: networkFailure,
	})
}

// watchSpace starts the guard that thins the proxy output while the log
// partition or the state directory runs short.
func (application *Daemon) watchSpace(ctx context.Context) {
	application.space = newSpaceGuard(application.Out, systemLogDir, application.StateDir)
	go application.space.run(ctx, spaceCheckInterval)
}

// startupConfiguration checks prerequisites before any network mutation.
func startupConfiguration(ctx context.Context, path string) (config.Config, config.Addressing, error) {
	value, err := config.Load(path)
	if err != nil {
		return config.Config{}, config.Addressing{}, fmt.Errorf("load configuration: %w", err)
	}
	addressing, err := value.WAN.Addressing()
	if err != nil {
		return config.Config{}, config.Addressing{}, fmt.Errorf("resolve WAN addressing: %w", err)
	}
	if err := proxycheck.Check(ctx); err != nil {
		return config.Config{}, config.Addressing{}, fmt.Errorf("check multicast proxy before startup: %w", err)
	}
	if err := waitDownstreams(ctx, value.LAN.Interfaces); err != nil {
		return config.Config{}, config.Addressing{}, fmt.Errorf("prepare proxy downstreams: %w", err)
	}
	return value, addressing, nil
}

// claimedNetwork holds the IPTV interface, the owner entry and the static
// network ownership of one run.
type claimedNetwork struct {
	link   netlink.Link
	owner  Owner
	static *staticRecord
}

// claimNetwork takes the daemon lock, prepares the IPTV interface and writes
// the owner file of this run. The returned function removes the static routes
// and address in the ownership file, the interface and the owner file, and
// releases the lock last.
func claimNetwork(value config.Config) (claimedNetwork, func() error, error) {
	release, err := lockDaemon(runtimeDir)
	if err != nil {
		return claimedNetwork{}, nil, fmt.Errorf("claim the IPTV network: %w", err)
	}
	static, err := loadStaticRecord(runtimeDir)
	if err != nil {
		return claimedNetwork{}, nil, errors.Join(err, release())
	}
	link, err := network.EnsureLink(value, filepath.Join(runtimeDir, vlanCreationIntentFile))
	if err != nil {
		return claimedNetwork{}, nil, errors.Join(fmt.Errorf("prepare the IPTV interface: %w", err), release())
	}
	owner, err := newOwner(network.Target(value), link)
	if err == nil {
		err = writeOwner(runtimeDir, owner)
	}
	if err != nil {
		return claimedNetwork{}, nil, errors.Join(err, network.RemoveLink(value, link), release())
	}

	return claimedNetwork{link: link, owner: owner, static: static}, func() error {
		removeOwnerFile := removeOwner(runtimeDir)
		removeStatic := static.release(func(ownership *network.StaticOwnership) error { return network.RemoveStatic(link, ownership) })

		return errors.Join(removeOwnerFile, removeStatic, network.RemoveLink(value, link), release())
	}, nil
}

// reportNATRelease logs the NAT rules a stop removed and returns the failure
// to remove the rest.
func (application *Daemon) reportNATRelease(ctx context.Context, removed []network.NATRule, err error) error {
	application.logRemovedNAT(ctx, removed)
	if err != nil {
		return fmt.Errorf("remove NAT rules on stop: %w", err)
	}

	return nil
}

// iptables discards a rule's counters with the rule.
func (application *Daemon) logRemovedNAT(ctx context.Context, removed []network.NATRule) {
	if len(removed) == 0 {
		return
	}
	log := application.Monitor.LineWriter(ctx, "nat")
	output := io.MultiWriter(application.Out, log)
	for _, rule := range removed {
		_, _ = fmt.Fprintf(output, "NAT rule removed: %s\n", rule)
	}
}

// supervised names the ways a started run can end.
type supervised struct {
	program string
	config  config.Config
	proxy   *managedProcess
	dhcp    *managedProcess
	network <-chan error
}

// supervise waits out a settling period before reporting readiness, so a
// proxy that fails immediately is reported as a startup failure.
func (application *Daemon) supervise(ctx context.Context, sources supervised) error {
	if err := sources.settle(ctx); err != nil {
		return err
	}
	if err := application.waitForProxyInterfaceRegistrationOrSupervisedFailure(ctx, sources, proxyInterfaceTimeout, func() error {
		return InspectProxyInterfaces(sources.config).Check()
	}); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}
	if sources.config.Proxy.Debug {
		application.logProxyInterfaceEvidence(sources.config)
	}
	_, _ = sdnotify.SdNotify(false, sdnotify.SdNotifyReady)
	_, _ = sdnotify.SdNotify(false, "STATUS=IPTV proxy is running")
	application.Monitor.Ready(ctx)
	stopMetrics := application.startTelemetryMetrics(ctx, sources.config)
	defer stopMetrics()
	return application.monitorProxy(ctx, sources)
}

func (sources supervised) settle(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return nil
	case <-sources.proxy.done:
		return sources.proxyStopped(ctx)
	case <-processDone(sources.dhcp):
		return sources.dhcpStopped(ctx)
	case cause := <-sources.network:
		return networkFailed(ctx, cause)
	case <-time.After(signalGrace):
	}
	return nil
}

func (application *Daemon) waitForProxyInterfaceRegistrationOrSupervisedFailure(ctx context.Context, sources supervised, timeout time.Duration, check func() error) error {
	deadline, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(healthCheckInterval)
	defer ticker.Stop()
	for {
		err := check()
		if err == nil {
			return nil
		}
		select {
		case <-sources.proxy.done:
			return sources.proxyStopped(ctx)
		case <-processDone(sources.dhcp):
			return sources.dhcpStopped(ctx)
		case cause := <-sources.network:
			return networkFailed(ctx, cause)
		case <-deadline.Done():
			if ctx.Err() != nil {
				return nil
			}
			return application.proxyInterfaceFailure(sources.config, errors.Join(err, fmt.Errorf("wait for proxy interfaces: %w", deadline.Err())))
		case <-ticker.C:
		}
	}
}

func (application *Daemon) monitorProxy(ctx context.Context, sources supervised) error {
	return application.monitorProxyInterfacesUntilRegistrationIsLostOrEvidenceStaysUnreadable(ctx, sources, proxyInterfaceMonitorInterval, consecutiveUnreadableProxyInterfaceSamplesBeforeFailure, func() error {
		return InspectProxyInterfaces(sources.config).Check()
	})
}

func (application *Daemon) monitorProxyInterfacesUntilRegistrationIsLostOrEvidenceStaysUnreadable(ctx context.Context, sources supervised, interval time.Duration, unreadableSamplesBeforeFailure int, check func() error) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	unreadable := consecutiveUnreadableProxyInterfaceEvidenceStreak{samplesBeforeFailure: unreadableSamplesBeforeFailure}
	for {
		select {
		case <-ctx.Done():
			_, _ = sdnotify.SdNotify(false, sdnotify.SdNotifyStopping)

			return nil
		case <-sources.proxy.done:
			return sources.proxyStopped(ctx)
		case <-processDone(sources.dhcp):
			return sources.dhcpStopped(ctx)
		case cause := <-sources.network:
			return networkFailed(ctx, cause)
		case <-ticker.C:
			// Exit through ordinary cleanup. systemd restarts the proxy only
			// after downstream readiness and ends the partial service.
			if _, err := unreadable.observeSampleReportingUnreadableWithinBoundOrFailure(check()); err != nil {
				return application.proxyInterfaceFailure(sources.config, err)
			}
		}
	}
}

func (application *Daemon) proxyInterfaceFailure(value config.Config, cause error) error {
	if application.Err != nil {
		_, _ = fmt.Fprintf(application.Err, "Proxy interface registration failed: %v\n", cause)
	}
	application.logProxyInterfaceEvidence(value)
	return fmt.Errorf("verify multicast proxy interfaces: %w", cause)
}

func (application *Daemon) logProxyInterfaceEvidence(value config.Config) {
	data, err := json.Marshal(InspectProxyInterfaces(value))
	if err == nil && application.Err != nil {
		_, _ = fmt.Fprintf(application.Err, "Kernel multicast interface evidence: %s\n", data)
	}
}

// stopping reports whether the daemon is shutting down. A stop signal sent
// to the whole process group reaches the children first; a child's exit
// therefore waits signalGrace for this process to observe the signal.
func stopping(ctx context.Context) bool {
	if ctx.Err() != nil {
		return true
	}
	grace := time.NewTimer(signalGrace)
	defer grace.Stop()
	select {
	case <-ctx.Done():
		return true
	case <-grace.C:
		return false
	}
}

func (sources supervised) proxyStopped(ctx context.Context) error {
	if stopping(ctx) {
		return nil
	}
	if sources.proxy.err != nil {
		return fmt.Errorf("%s exited: %w", sources.program, sources.proxy.err)
	}

	return errProxyExited
}

func (sources supervised) dhcpStopped(ctx context.Context) error {
	if stopping(ctx) {
		return nil
	}

	return unexpectedProcessExit("DHCP client", sources.dhcp.err)
}

func networkFailed(ctx context.Context, cause error) error {
	if stopping(ctx) {
		return nil
	}

	return fmt.Errorf("keep the IPTV network configured: %w", cause)
}

func writeProxyConfig(value config.Config) error {
	rendered, err := renderProxyConfig(value)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(runtimeStatePath), filemode.PrivateDir); err != nil {
		return fmt.Errorf("create the daemon runtime directory: %w", err)
	}
	if err := atomicfile.Write(proxyConfigPath, []byte(rendered), filemode.PrivateFile); err != nil {
		return fmt.Errorf("write the proxy configuration: %w", err)
	}

	return nil
}

// launchProxy starts the multicast proxy and returns it with the function
// that stops it and closes its output.
func (application *Daemon) launchProxy(ctx context.Context, value config.Config) (*managedProcess, func() error, error) {
	proxy, output, err := application.proxyCommand(ctx, value)
	if err != nil {
		return nil, nil, err
	}
	state := RuntimeState{StartedAt: time.Now().UTC(), Proxy: value.Proxy.Program, Target: network.Target(value)}

	return startProxyReleaseItsTerminalAndRemoveTheRuntimeStateOnEveryFailureOrStop(proxy, output, runtimeStatePath, state)
}

func (application *Daemon) proxyCommand(ctx context.Context, value config.Config) (*exec.Cmd, *processOutput, error) {
	arguments := proxyArguments(value)
	binary, err := exec.LookPath(value.Proxy.Program)
	if err != nil {
		binary, arguments, err = runtimebundle.Command(application.StateDir, value.Proxy.Program, arguments)
		if err != nil {
			return nil, nil, fmt.Errorf("find %s: %w", value.Proxy.Program, err)
		}
	}
	proxy := exec.CommandContext(ctx, binary, arguments...)
	proxyLog := application.Monitor.LineWriter(ctx, "proxy")
	stdout, stderr := application.space.filter(application.Out), application.space.filter(application.Err)
	out := io.MultiWriter(stdout, proxyLog)
	proxy.Stderr = io.MultiWriter(stderr, proxyLog)
	output, err := attachTerminal(proxy, out)
	if err != nil {
		_, _ = fmt.Fprintf(application.Err, "%s output through a pipe: %v\n", value.Proxy.Program, err)
		proxy.Stdout = out
		output = &processOutput{}
	}
	output.flush = func() { flushLines(stdout, stderr) }
	proxy.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	configureGracefulStop(proxy)

	return proxy, output, nil
}

// improxyDebugLogLevel is the -d value for debug mode. improxy numbers its
// priorities from zero: FATAL 0, ERROR 1, WARNING 2, INFO 3, DEBUG 4. DEBUG
// prints a line per forwarded data packet, which fills a UDM Pro's 1 GB log
// partition within days. INFO reports joins, leaves, queries and querier
// changes.
const improxyDebugLogLevel = "3"

func proxyArguments(value config.Config) []string {
	if value.Proxy.Program == config.ProxyImproxy {
		arguments := []string{}
		if value.Proxy.Debug {
			arguments = append(arguments, "-d", improxyDebugLogLevel)
		}

		return append(arguments, "-c", proxyConfigPath)
	}
	arguments := []string{"-n"}
	if value.Proxy.Debug {
		arguments = append(arguments, "-d", "-v")
	}

	return append(arguments, proxyConfigPath)
}

// startConnection brings up either the DHCP client or the static IPTV
// address, returning the channel that reports the mode's later failures.
func (application *Daemon) startConnection(ctx context.Context, value config.Config, addressing config.Addressing, claimed claimedNetwork) (*managedProcess, <-chan error, error) {
	if addressing.DHCP() {
		return application.startDHCPConnection(ctx, value, addressing, claimed)
	}
	var staticFailure <-chan error
	if addressing.Static().IsValid() || len(value.WAN.StaticRoutes) > 0 {
		var err error
		staticFailure, err = application.startStaticReconciler(ctx, value, addressing, claimed)
		if err != nil {
			return nil, nil, err
		}
	}

	adopt, ownRoutes := application.staticRouteAdoption()
	claimAddress, ownAddress := application.firstStart(network.StaticAddressOwnedFile)
	if err := claimed.static.change(func(ownership *network.StaticOwnership) error {
		if prefix := addressing.Static(); claimAddress && prefix.IsValid() {
			ownership.Claim(prefix)
		}

		return network.ApplyStatic(value, addressing, claimed.link, adopt, ownership)
	}); err != nil {
		return nil, staticFailure, fmt.Errorf("apply the static IPTV network: %w", err)
	}
	if err := errors.Join(ownRoutes(), ownAddress()); err != nil {
		return nil, staticFailure, err
	}

	return nil, staticFailure, nil
}

func (application *Daemon) startDHCPConnection(ctx context.Context, value config.Config, addressing config.Addressing, claimed claimedNetwork) (*managedProcess, <-chan error, error) {
	subscribers := dhcpConnectionSubscribers{staticNetwork: kernelStaticNetworkSubscribers(), leaseAddresses: netlink.AddrSubscribeWithOptions}

	return application.startDHCPConnectionThrough(ctx, subscribers, value, addressing, claimed)
}

type dhcpConnectionSubscribers struct {
	staticNetwork  staticNetworkSubscribers
	leaseAddresses netlinkAddressSubscriber
}

func (application *Daemon) startDHCPConnectionThrough(ctx context.Context, subscribers dhcpConnectionSubscribers, value config.Config, addressing config.Addressing, claimed claimedNetwork) (*managedProcess, <-chan error, error) {
	_, _ = sdnotify.SdNotify(false, "STATUS=Waiting for the IPTV DHCP lease")
	if err := network.ResetLease(claimed.link); err != nil {
		return nil, nil, fmt.Errorf("reset previous DHCP lease: %w", err)
	}
	adopt, ownRoutes := application.staticRouteAdoption()
	if err := claimed.static.change(func(ownership *network.StaticOwnership) error {
		return network.ApplyStaticRoutes(value, claimed.link, adopt, ownership)
	}); err != nil {
		return nil, nil, fmt.Errorf("apply the configured IPTV routes: %w", err)
	}
	if err := ownRoutes(); err != nil {
		return nil, nil, err
	}
	routes, stopTheStaticRouteReconciler, err := application.startTheStaticRouteReconcilerOfADHCPConnection(ctx, subscribers.staticNetwork, value, addressing, claimed)
	if err != nil {
		return nil, nil, err
	}
	dhcp, err := application.startDHCP(ctx, value, claimed.owner.Token)
	if err != nil {
		stopTheStaticRouteReconciler()

		return dhcp, nil, err
	}
	lost, err := watchLeaseAddress(ctx, subscribers.leaseAddresses, claimed.link)
	if err != nil {
		stopTheStaticRouteReconciler()

		return dhcp, nil, fmt.Errorf("watch the IPTV DHCP address: %w", err)
	}
	if len(value.WAN.StaticRoutes) == 0 {
		return dhcp, lost, nil
	}

	return dhcp, firstFailure(ctx, lost, routes), nil
}

func (application *Daemon) startTheStaticRouteReconcilerOfADHCPConnection(ctx context.Context, subscribers staticNetworkSubscribers, value config.Config, addressing config.Addressing, claimed claimedNetwork) (<-chan error, func(), error) {
	if len(value.WAN.StaticRoutes) == 0 {
		return nil, func() {}, nil
	}
	reconcilerContext, stopTheReconciler := context.WithCancel(ctx)
	failures, err := application.startStaticReconcilerThrough(reconcilerContext, subscribers, value, addressing, claimed)
	if err != nil {
		stopTheReconciler()

		return nil, nil, err
	}

	return failures, stopTheReconciler, nil
}

// firstFailure forwards the first failure that either channel reports.
func firstFailure(ctx context.Context, left, right <-chan error) <-chan error {
	merged := make(chan error, 1)
	go func() {
		select {
		case <-ctx.Done():
		case err := <-left:
			merged <- err
		case err := <-right:
			merged <- err
		}
	}()

	return merged
}

// Before the ownership marker exists, the first start takes over the
// unmarked routes an earlier version left on the uplink.
func (application *Daemon) staticRouteAdoption() (bool, func() error) {
	return application.firstStart(network.StaticRoutesOwnedFile)
}

// firstStart reports whether the marker in the state directory is absent,
// with the function that writes it.
func (application *Daemon) firstStart(name string) (bool, func() error) {
	marker := filepath.Join(application.StateDir, name)
	if _, err := os.Stat(marker); err == nil {
		return false, func() error { return nil }
	}

	return true, func() error {
		if err := atomicfile.Write(marker, []byte{}, filemode.PrivateFile); err != nil {
			return fmt.Errorf("write the ownership marker %s: %w", name, err)
		}

		return nil
	}
}

func (application *Daemon) startStaticReconciler(ctx context.Context, value config.Config, addressing config.Addressing, claimed claimedNetwork) (<-chan error, error) {
	return application.startStaticReconcilerThrough(ctx, kernelStaticNetworkSubscribers(), value, addressing, claimed)
}

func kernelStaticNetworkSubscribers() staticNetworkSubscribers {
	return staticNetworkSubscribers{addresses: netlink.AddrSubscribeWithOptions, links: netlink.LinkSubscribeWithOptions}
}

type staticNetworkSubscribers struct {
	addresses netlinkAddressSubscriber
	links     netlinkLinkSubscriber
}

type staticNetworkChanges struct {
	addresses <-chan netlink.AddrUpdate
	links     <-chan netlink.LinkUpdate
}

func (application *Daemon) startStaticReconcilerThrough(ctx context.Context, subscribers staticNetworkSubscribers, value config.Config, addressing config.Addressing, claimed claimedNetwork) (<-chan error, error) {
	failures := make(chan error, 1)
	addresses, stopAddresses, err := openAddressUpdatesWithADrainingStop(ctx, subscribers.addresses, failures)
	if err != nil {
		return nil, err
	}
	links, stopLinks, err := openLinkUpdatesWithADrainingStop(ctx, subscribers.links, failures)
	if err != nil {
		stopAddresses()

		return nil, err
	}
	go func() {
		defer stopAddresses()
		defer stopLinks()
		application.restoreStaticNetwork(ctx, value, addressing, claimed, staticNetworkChanges{addresses: addresses, links: links}, failures)
	}()

	return failures, nil
}

type netlinkAddressSubscriber func(updates chan<- netlink.AddrUpdate, done <-chan struct{}, options netlink.AddrSubscribeOptions) error

type netlinkLinkSubscriber func(updates chan<- netlink.LinkUpdate, done <-chan struct{}, options netlink.LinkSubscribeOptions) error

type netlinkAddressChangeConsumer func(updates <-chan netlink.AddrUpdate, failures chan<- error)

func subscribeToAddressChangesThrough(ctx context.Context, subscribe netlinkAddressSubscriber, consume netlinkAddressChangeConsumer) (<-chan error, error) {
	failures := make(chan error, 1)
	updates, stopReader, err := openAddressUpdatesWithADrainingStop(ctx, subscribe, failures)
	if err != nil {
		return nil, err
	}
	go func() {
		defer stopReader()
		consume(updates, failures)
	}()

	return failures, nil
}

func openAddressUpdatesWithADrainingStop(ctx context.Context, subscribe netlinkAddressSubscriber, failures chan<- error) (<-chan netlink.AddrUpdate, func(), error) {
	updates, stopReader, err := openNetlinkUpdatesWithADrainingStop(ctx, addressUpdateBuffer, func(updates chan<- netlink.AddrUpdate, done <-chan struct{}) error {
		return subscribe(updates, done, netlink.AddrSubscribeOptions{ErrorCallback: func(err error) { reportFailure(failures, err) }})
	})
	if err != nil {
		return nil, nil, fmt.Errorf("subscribe to address changes: %w", err)
	}

	return updates, stopReader, nil
}

func openLinkUpdatesWithADrainingStop(ctx context.Context, subscribe netlinkLinkSubscriber, failures chan<- error) (<-chan netlink.LinkUpdate, func(), error) {
	updates, stopReader, err := openNetlinkUpdatesWithADrainingStop(ctx, linkUpdateBuffer, func(updates chan<- netlink.LinkUpdate, done <-chan struct{}) error {
		return subscribe(updates, done, netlink.LinkSubscribeOptions{ErrorCallback: func(err error) { reportFailure(failures, err) }})
	})
	if err != nil {
		return nil, nil, fmt.Errorf("subscribe to link changes: %w", err)
	}

	return updates, stopReader, nil
}

func openNetlinkUpdatesWithADrainingStop[Update any](ctx context.Context, buffer int, subscribe func(updates chan<- Update, done <-chan struct{}) error) (<-chan Update, func(), error) {
	updates := make(chan Update, buffer)
	readerContext, stopReader := context.WithCancel(ctx)
	if err := subscribe(updates, readerContext.Done()); err != nil {
		stopReader()

		return nil, nil, err
	}

	return updates, func() { stopReaderAndDrainUpdatesUntilTheReaderCloses(stopReader, updates) }, nil
}

// The vishvananda/netlink v1.3.1 readers send each update without watching
// done and close updates when they exit.
func stopReaderAndDrainUpdatesUntilTheReaderCloses[Update any](stopReader context.CancelFunc, updates <-chan Update) {
	stopReader()
	for range updates {
	}
}

func reportSubscriptionClosedUnlessContextEnded(ctx context.Context, failures chan<- error, closed error) {
	if ctx.Err() == nil {
		reportFailure(failures, closed)
	}
}

// reportFailure keeps the first failure without blocking the netlink reader.
func reportFailure(failures chan<- error, cause error) {
	select {
	case failures <- cause:
	default:
	}
}

// restoreStaticNetwork applies the static address and routes again after the
// static address is deleted, and the routes again after an address is added
// to the link or the link comes up. Linux removes a link's routes with its
// last IPv4 address or when the link goes down, and leaves them out when the
// address or the link returns. Replacing an address reports it as added, so
// an added address reapplies only the routes.
func (application *Daemon) restoreStaticNetwork(ctx context.Context, value config.Config, addressing config.Addressing, claimed claimedNetwork, changes staticNetworkChanges, failures chan<- error) {
	for {
		apply, open := application.waitForTheNextStaticNetworkChange(ctx, value, addressing, claimed.link, changes, failures)
		if !open {
			return
		}
		if apply == nil {
			continue
		}
		err := claimed.static.change(apply)
		if errors.Is(err, errStaticRecordReleased) {
			return
		}
		if err != nil {
			reportFailure(failures, err)

			return
		}
	}
}

func (application *Daemon) waitForTheNextStaticNetworkChange(ctx context.Context, value config.Config, addressing config.Addressing, link netlink.Link, changes staticNetworkChanges, failures chan<- error) (func(*network.StaticOwnership) error, bool) {
	select {
	case <-ctx.Done():
		return nil, false
	case update, ok := <-changes.addresses:
		if !ok {
			reportSubscriptionClosedUnlessContextEnded(ctx, failures, errAddressSubscriptionClosed)

			return nil, false
		}
		adoptUntilTheFirstStartWritesItsMarker, _ := application.staticRouteAdoption()

		return staticReapplication(value, addressing, link, adoptUntilTheFirstStartWritesItsMarker, update), true
	case update, ok := <-changes.links:
		if !ok {
			reportSubscriptionClosedUnlessContextEnded(ctx, failures, errLinkSubscriptionClosed)

			return nil, false
		}
		adoptUntilTheFirstStartWritesItsMarker, _ := application.staticRouteAdoption()

		return staticRouteReapplicationAfterTheLinkComesUp(value, link, adoptUntilTheFirstStartWritesItsMarker, update), true
	}
}

func staticAddressDeleted(prefix netip.Prefix, linkIndex int, update netlink.AddrUpdate) bool {
	if !prefix.IsValid() || update.NewAddr || update.LinkIndex != linkIndex {
		return false
	}
	if !update.LinkAddress.IP.Equal(prefix.Addr().AsSlice()) {
		return false
	}
	bits, size := update.LinkAddress.Mask.Size()

	return size == 32 && bits == prefix.Bits()
}

// staticReapplication returns the change an address update calls for, or nil.
func staticReapplication(value config.Config, addressing config.Addressing, link netlink.Link, adopt bool, update netlink.AddrUpdate) func(*network.StaticOwnership) error {
	index := link.Attrs().Index
	switch {
	case staticAddressDeleted(addressing.Static(), index, update):
		return func(ownership *network.StaticOwnership) error {
			return restoreTheStaticAddressAndTheConfiguredRoutesUnlessTheLinkIsDown(value, addressing, link, adopt, ownership)
		}
	case addressAdded(index, update) && len(value.WAN.StaticRoutes) > 0:
		return func(ownership *network.StaticOwnership) error {
			return reinstallTheConfiguredRoutesUnlessTheLinkIsDown(value, link, adopt, ownership, "an IPv4 address was added to "+link.Attrs().Name)
		}
	default:
		return nil
	}
}

func addressAdded(linkIndex int, update netlink.AddrUpdate) bool {
	return update.NewAddr && update.LinkIndex == linkIndex && update.LinkAddress.IP.To4() != nil
}

func staticRouteReapplicationAfterTheLinkComesUp(value config.Config, link netlink.Link, adopt bool, update netlink.LinkUpdate) func(*network.StaticOwnership) error {
	if len(value.WAN.StaticRoutes) == 0 || !linkCameUpAdministratively(link.Attrs().Index, update) {
		return nil
	}

	return func(ownership *network.StaticOwnership) error {
		return reinstallTheConfiguredRoutesUnlessTheLinkIsDown(value, link, adopt, ownership, link.Attrs().Name+" came up")
	}
}

// The kernel refuses a route on a down link with ENETDOWN and announces the next up.
func reinstallTheConfiguredRoutesUnlessTheLinkIsDown(value config.Config, link netlink.Link, adopt bool, ownership *network.StaticOwnership, event string) error {
	if err := network.ApplyStaticRoutes(value, link, adopt, ownership); err != nil && !errors.Is(err, unix.ENETDOWN) {
		return fmt.Errorf("reinstall the configured routes after %s: %w", event, err)
	}

	return nil
}

// Linux accepts an IPv4 address on a down link and refuses its routes with ENETDOWN until the next up.
func restoreTheStaticAddressAndTheConfiguredRoutesUnlessTheLinkIsDown(value config.Config, addressing config.Addressing, link netlink.Link, adopt bool, ownership *network.StaticOwnership) error {
	if err := network.ApplyStatic(value, addressing, link, adopt, ownership); err != nil && !errors.Is(err, unix.ENETDOWN) {
		return fmt.Errorf("restore the deleted static address %s on %s: %w", addressing.Static(), link.Attrs().Name, err)
	}

	return nil
}

// Linux deletes a link's IPv4 routes when the link goes administratively down
// and marks them linkdown on a carrier loss.
func linkCameUpAdministratively(linkIndex int, update netlink.LinkUpdate) bool {
	return update.Header.Type == unix.RTM_NEWLINK && update.Attrs().Index == linkIndex && update.Attrs().Flags&net.FlagUp != 0
}

func unexpectedProcessExit(name string, err error) error {
	if err != nil {
		return fmt.Errorf("%s %w: %w", name, errProcessExited, err)
	}

	return fmt.Errorf("%s %w", name, errProcessExited)
}

func (application *Daemon) startDHCP(ctx context.Context, value config.Config, owner string) (*managedProcess, error) {
	var done *managedProcess
	err := application.Monitor.Run(ctx, "dhcp.acquire", func(ctx context.Context) error {
		var err error
		done, err = application.startDHCPClient(ctx, value, owner)

		return err
	})
	if err != nil {
		return done, fmt.Errorf("acquire the IPTV DHCP lease: %w", err)
	}

	return done, nil
}

func (application *Daemon) startDHCPClient(ctx context.Context, value config.Config, owner string) (*managedProcess, error) {
	hook := filepath.Join(application.StateDir, "bin", "udhcpc-hook")
	if err := requireExecutableDHCPHook(hook); err != nil {
		return nil, err
	}
	arguments := dhcpArguments(value, hook)
	binary := "udhcpc"
	if _, err := exec.LookPath(binary); err != nil {
		binary = "busybox"
		arguments = append([]string{"udhcpc"}, arguments...)
	}
	client := exec.CommandContext(ctx, binary, arguments...)
	dhcpLog := application.Monitor.LineWriter(ctx, "udhcpc")
	client.Stdout, client.Stderr = io.MultiWriter(application.Out, dhcpLog), io.MultiWriter(application.Err, dhcpLog)
	client.Env = dhcpEnvironment(application.ConfigPath, application.StateDir, owner)
	client.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	configureGracefulStop(client)
	process, err := startProcess(client)
	if err != nil {
		return nil, fmt.Errorf("start DHCP client: %w", err)
	}
	if err := waitDHCPLease(ctx, process, productionDHCPLeaseWaitSchedule, network.Target(value), owner); err != nil {
		return nil, errors.Join(err, process.stop())
	}
	return process, nil
}

func requireExecutableDHCPHook(hookPath string) error {
	info, err := os.Stat(hookPath)
	if err != nil {
		return fmt.Errorf("check the DHCP hook: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%w: %s has mode %s", errDHCPHookNotExecutable, hookPath, info.Mode())
	}

	return nil
}

// The hook records udhcpc's lower-case environment as lease options. A clean
// child environment prevents inherited credentials or even stale option names
// from being mistaken for data supplied by the DHCP server.
func dhcpEnvironment(configPath, stateDir, owner string) []string {
	environment := []string{
		"PATH=" + os.Getenv("PATH"),
		"UDM_IPTV_CONFIG=" + configPath,
		"UDM_IPTV_STATE_DIR=" + stateDir,
		OwnerEnvironment + "=" + owner,
	}
	if metric, ok := os.LookupEnv("IF_METRIC"); ok {
		environment = append(environment, "IF_METRIC="+metric)
	}
	return environment
}

// dhcpArguments makes the retry policy explicit. User options come last so
// installations can override it, but acquisition still has a bounded deadline.
func dhcpArguments(value config.Config, hook string) []string {
	return slices.Concat([]string{"-f", "-R", "-t", "3", "-T", "3", "-A", "2", "-p", "/run/udm-iptv/udhcpc.pid", "-s", hook, "-i", network.Target(value)}, value.WAN.DHCPOptions)
}

// waitDHCPLease waits until the hook records that it applied a lease of
// this run to target. An address on the interface is not enough: the hook
// sets it before the routes, and a route it could not install is a failure.
func waitDHCPLease(ctx context.Context, process *managedProcess, schedule dhcpLeaseWaitSchedule, target, owner string) error {
	deadline := time.NewTimer(schedule.acquireTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(schedule.pollInterval)
	defer ticker.Stop()
	var lastLeaseStateReadFailure error
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for the DHCP lease: %w", ctx.Err())
		case <-process.done:
			return unexpectedProcessExit("DHCP client before applying a lease", process.err)
		case <-deadline.C:
			return dhcpLeaseTimeoutWithTheLastLeaseStateReadFailure(lastLeaseStateReadFailure)
		case <-ticker.C:
			state, err := readLeaseState(schedule.leaseStatePath)
			lastLeaseStateReadFailure = nil
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					lastLeaseStateReadFailure = err
				}

				continue
			}
			ready, err := leaseReady(state, target, owner)
			if err != nil {
				return err
			}
			if ready {
				return nil
			}
		}
	}
}

func dhcpLeaseTimeoutWithTheLastLeaseStateReadFailure(lastLeaseStateReadFailure error) error {
	if lastLeaseStateReadFailure == nil {
		return errDHCPLeaseTimeout
	}

	return fmt.Errorf("%w: the last lease state read failed: %w", errDHCPLeaseTimeout, lastLeaseStateReadFailure)
}

func configureGracefulStop(command *exec.Cmd) {
	command.Cancel = func() error {
		if command.Process == nil {
			return os.ErrProcessDone
		}

		return syscall.Kill(-command.Process.Pid, syscall.SIGTERM)
	}
	command.WaitDelay = processWaitDelay
}

func renderProxyConfig(value config.Config) (string, error) {
	target := network.Target(value)
	if value.Proxy.Program == config.ProxyImproxy {
		return renderIMProxyConfig(value, target), nil
	}

	return renderIGMPProxyConfig(value, target)
}

func renderIMProxyConfig(value config.Config, target string) string {
	var output strings.Builder
	fmt.Fprintf(&output, "igmp enable version %d\n", value.Proxy.IGMPVersion)
	if value.Proxy.MLDVersion == 0 {
		output.WriteString("mld disable\n")
	} else {
		fmt.Fprintf(&output, "mld enable version %d\n", value.Proxy.MLDVersion)
	}
	if value.Proxy.QuickLeave {
		output.WriteString("quickleave enable\n")
	} else {
		output.WriteString("quickleave disable\n")
	}
	fmt.Fprintf(&output, "upstream %s\n", target)
	for _, name := range value.LAN.Interfaces {
		fmt.Fprintf(&output, "downstream %s\n", name)
	}

	return output.String()
}

func renderIGMPProxyConfig(value config.Config, target string) (string, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return "", fmt.Errorf("list network interfaces: %w", err)
	}
	var output strings.Builder
	if value.Proxy.QuickLeave {
		output.WriteString("quickleave\n")
	}
	fmt.Fprintf(&output, "phyint %s upstream ratelimit 0 threshold 1\n", target)
	for _, prefix := range value.Proxy.SourceRanges {
		fmt.Fprintf(&output, "  altnet %s\n", prefix)
	}
	downstream := make(map[string]bool, len(value.LAN.Interfaces))
	for _, name := range value.LAN.Interfaces {
		downstream[name] = true
	}
	for _, iface := range interfaces {
		switch {
		case downstream[iface.Name]:
			fmt.Fprintf(&output, "phyint %s downstream ratelimit 0 threshold 1\n", iface.Name)
		case iface.Name != "lo" && iface.Name != target:
			fmt.Fprintf(&output, "phyint %s disabled\n", iface.Name)
		}
	}

	return output.String(), nil
}

func removeIgnoringError(path string) {
	_ = os.Remove(path)
}
