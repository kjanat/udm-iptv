//go:build linux && integration

package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/filemode"
	"github.com/kjanat/udm-iptv/internal/network"
)

const (
	daemonHelperMarker = "process-daemon"
	daemonAcquiring    = "DHCP_WAIT"
	daemonReturned     = "DAEMON_RETURN "
	daemonWait         = 10 * time.Second

	dhcpDaemonFixtureLeaseAddress = "192.0.2.60/24"
)

// TestDaemonHelper runs Daemon.Run as a child process of the ownership test.
func TestDaemonHelper(t *testing.T) {
	if os.Args[len(os.Args)-1] != daemonHelperMarker {
		return
	}
	daemon := &Daemon{ConfigPath: os.Getenv("UDM_IPTV_CONFIG"), StateDir: os.Getenv("UDM_IPTV_STATE_DIR"), Out: os.Stdout, Err: os.Stderr}
	err := daemon.Run(t.Context())
	_, _ = fmt.Fprintf(os.Stdout, "%s%v\n", daemonReturned, err)
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

type daemonProcess struct {
	command   *exec.Cmd
	acquiring chan struct{}
	done      chan struct{}
	stderr    *bytes.Buffer
	result    string
	waitErr   error
}

// CI runs this test with privileges; every change lives in private network
// and mount namespaces.
func TestSecondDaemonCannotTakeTheIPTVNetwork(t *testing.T) {
	enterPrivateRuntime(t)
	if err := netlink.LinkAdd(&netlink.Dummy{Name: "wan-test"}); err != nil {
		t.Fatal(err)
	}
	configPath, stateDir, target := daemonFixture(t)

	first := startDaemon(t, configPath, stateDir)
	created := waitAcquiring(t, first, target)
	owner := assertOwnedBy(t, first, created)

	second := startDaemon(t, configPath, stateDir)
	assertRefused(t, second, first)
	assertLinkIndex(t, target, created.Attrs().Index)
	if still, err := ReadOwner(); err != nil || still != owner {
		t.Fatalf("owner record after refused run: %+v (%v)", still, err)
	}

	stopDaemon(t, first)
	assertReleased(t, target)

	third := startDaemon(t, configPath, stateDir)
	assertOwnedBy(t, third, waitAcquiring(t, third, target))
	stopDaemon(t, third)
}

// A static run on an untagged uplink removes its address and routes on stop.
// A route of another owner with the same protocol number stays in the table.
func TestStaticRunReleasesOnlyWhatItAdded(t *testing.T) {
	enterPrivateRuntime(t)
	uplink := addUpLink(t, "wan-test")
	administrator := addUpLink(t, "admin-test")
	foreign := onLinkRoute(t, administrator, "198.18.0.0/15")
	foreign.Protocol = netlink.RouteProtocol(200)
	if err := netlink.RouteAdd(&foreign); err != nil {
		t.Fatal(err)
	}
	configPath, stateDir := staticDaemonFixture(t, "10.20.30.2/24")

	process := startDaemon(t, configPath, stateDir)
	waitProxyStarted(t, process)
	assertAddress(t, uplink, "10.20.30.2/24", true)
	assertRoute(t, uplink, "198.51.100.0/24", true)
	assertRoute(t, administrator, "198.18.0.0/15", true)
	if _, err := os.Stat(filepath.Join(runtimeDir, staticRecordFile)); err != nil {
		t.Fatalf("static network file: %v", err)
	}

	stopStaticDaemon(t, process)
	assertAddress(t, uplink, "10.20.30.2/24", false)
	assertRoute(t, uplink, "198.51.100.0/24", false)
	assertRoute(t, administrator, "198.18.0.0/15", true)
	if _, err := os.Stat(filepath.Join(runtimeDir, staticRecordFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("static network file after stop: %v", err)
	}
}

// Linux removes the configured routes with an externally assigned uplink's
// last address. The daemon installs them again when an address returns.
func TestStaticRoutesReturnWithTheUplinkAddress(t *testing.T) {
	enterPrivateRuntime(t)
	uplink := addUpLink(t, "wan-test")
	firmware := mustAddress(t, "192.0.2.50/24")
	if err := netlink.AddrAdd(uplink, firmware); err != nil {
		t.Fatal(err)
	}
	configPath, stateDir := staticDaemonFixture(t, "")

	process := startDaemon(t, configPath, stateDir)
	waitProxyStarted(t, process)
	assertRoute(t, uplink, "198.51.100.0/24", true)
	if err := netlink.AddrDel(uplink, firmware); err != nil {
		t.Fatal(err)
	}
	assertRoute(t, uplink, "198.51.100.0/24", false)
	if err := netlink.AddrAdd(uplink, firmware); err != nil {
		t.Fatal(err)
	}
	waitForTheConfiguredRoute(t, uplink)

	stopStaticDaemon(t, process)
	assertAddress(t, uplink, "192.0.2.50/24", true)
	assertRoute(t, uplink, "198.51.100.0/24", false)
}

// Taking a link down removes its routes, leaves its IPv4 addresses and sends
// no address event.
func TestStaticRoutesReturnAfterTheUplinkGoesDownAndUp(t *testing.T) {
	for name, fixture := range map[string]func(*testing.T) (string, string){
		"static address": func(t *testing.T) (string, string) {
			t.Helper()

			return staticDaemonFixture(t, "10.20.30.2/24")
		},
		"DHCP lease": func(t *testing.T) (string, string) {
			t.Helper()

			return dhcpDaemonFixture(t)
		},
	} {
		t.Run(name, func(t *testing.T) {
			enterPrivateRuntime(t)
			uplink := addUpLink(t, "wan-test")
			configPath, stateDir := fixture(t)

			process := startDaemon(t, configPath, stateDir)
			waitProxyStarted(t, process)
			assertRoute(t, uplink, reconcilerConfiguredRoute, true)
			if err := netlink.LinkSetDown(uplink); err != nil {
				t.Fatal(err)
			}
			assertRoute(t, uplink, reconcilerConfiguredRoute, false)
			if err := netlink.LinkSetUp(uplink); err != nil {
				t.Fatal(err)
			}
			waitForTheConfiguredRoute(t, uplink)

			stopStaticDaemon(t, process)
			assertRoute(t, uplink, reconcilerConfiguredRoute, false)
		})
	}
}

func TestStaticRunStopsWhileTheUplinkIsDown(t *testing.T) {
	enterPrivateRuntime(t)
	uplink := addUpLink(t, "wan-test")
	configPath, stateDir := staticDaemonFixture(t, "10.20.30.2/24")

	process := startDaemon(t, configPath, stateDir)
	waitProxyStarted(t, process)
	if err := netlink.LinkSetDown(uplink); err != nil {
		t.Fatal(err)
	}
	stopStaticDaemon(t, process)
	if _, err := os.Stat(filepath.Join(runtimeDir, staticRecordFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("static network file after a stop on a down uplink: %v", err)
	}
	if err := netlink.LinkSetUp(uplink); err != nil {
		t.Fatal(err)
	}
	assertAddress(t, uplink, "10.20.30.2/24", false)
	assertRoute(t, uplink, reconcilerConfiguredRoute, false)
}

func TestStaticRunRestoresTheStaticAddressDeletedWhileTheUplinkIsDownAndTheRoutesAtTheNextUp(t *testing.T) {
	enterPrivateRuntime(t)
	uplink := addUpLink(t, "wan-test")
	configPath, stateDir := staticDaemonFixture(t, reconcilerStaticAddress)

	process := startDaemon(t, configPath, stateDir)
	waitProxyStarted(t, process)
	setLinkDownAndAssertTheConfiguredRouteIsGone(t, uplink)
	if err := netlink.AddrDel(uplink, mustAddress(t, reconcilerStaticAddress)); err != nil {
		t.Fatal(err)
	}
	waitAddresses(t, uplink, []string{reconcilerStaticAddress})
	assertRoute(t, uplink, reconcilerConfiguredRoute, false)
	if err := netlink.LinkSetUp(uplink); err != nil {
		t.Fatal(err)
	}
	waitForTheConfiguredRoute(t, uplink)
	assertAddress(t, uplink, reconcilerStaticAddress, true)
	assertTheRunIsAlive(t, process)

	stopStaticDaemon(t, process)
	assertAddress(t, uplink, reconcilerStaticAddress, false)
	assertRoute(t, uplink, reconcilerConfiguredRoute, false)
}

func assertTheRunIsAlive(t *testing.T, process *daemonProcess) {
	t.Helper()
	select {
	case <-process.done:
		t.Fatalf("daemon ended: %s (%v)\n%s", process.result, process.waitErr, process.stderr)
	default:
	}
}

// A preview build before static-network.json left its static address on the
// untagged uplink after a stop. The first start of this build takes the
// address over, and later starts leave an address already on the uplink to
// the firmware.
func TestStaticRunTakesOverTheAddressOfAnEarlierBuild(t *testing.T) {
	enterPrivateRuntime(t)
	uplink := addUpLink(t, "wan-test")
	left := mustAddress(t, "10.20.30.2/24")
	if err := netlink.AddrAdd(uplink, left); err != nil {
		t.Fatal(err)
	}
	configPath, stateDir := staticDaemonFixture(t, "10.20.30.2/24")

	first := startDaemon(t, configPath, stateDir)
	waitProxyStarted(t, first)
	stopStaticDaemon(t, first)
	assertAddress(t, uplink, "10.20.30.2/24", false)
	if _, err := os.Stat(filepath.Join(stateDir, network.StaticAddressOwnedFile)); err != nil {
		t.Fatalf("ownership marker after the first start: %v", err)
	}

	if err := netlink.AddrAdd(uplink, left); err != nil {
		t.Fatal(err)
	}
	second := startDaemon(t, configPath, stateDir)
	waitProxyStarted(t, second)
	stopStaticDaemon(t, second)
	assertAddress(t, uplink, "10.20.30.2/24", true)
}

func TestStaticRunOnItsOwnVLANRetiresStrayAddressesAndStops(t *testing.T) {
	enterPrivateRuntime(t)
	addUpLink(t, "wan-test")
	configPath, stateDir := staticDaemonFixture(t, "10.20.30.2/24")
	value, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	value.WAN.VLAN = config.DefaultKPN().WAN.VLAN
	if err := config.Save(configPath, value); err != nil {
		t.Fatal(err)
	}
	target := network.Target(value)

	process := startDaemon(t, configPath, stateDir)
	waitProxyStarted(t, process)
	vlan, err := netlink.LinkByName(target)
	if err != nil {
		t.Fatal(err)
	}
	assertAddress(t, vlan, "10.20.30.2/24", true)
	administratorRoute := onLinkRoute(t, vlan, "203.0.113.0/24")
	administratorRoute.Protocol = unix.RTPROT_BOOT
	if err := netlink.RouteAdd(&administratorRoute); err != nil {
		t.Fatal(err)
	}
	if err := netlink.AddrAdd(vlan, mustAddress(t, "192.0.2.9/24")); err != nil {
		t.Fatal(err)
	}
	if err := netlink.AddrDel(vlan, mustAddress(t, "10.20.30.2/24")); err != nil {
		t.Fatal(err)
	}
	waitAddresses(t, vlan, []string{"10.20.30.2/24"})

	stopStaticDaemon(t, process)
	assertReleased(t, target)
}

const (
	staticReconcilerHelperMarker = "process-static-reconciler"
	staticReconcilerTrigger      = "UDM_IPTV_TEST_RECONCILER_TRIGGER"
	staticReconcilerResult       = "RECONCILER_RESULT "
	staticReconcilerAdopted      = "adopted"
	triggerForeignAddressAdded   = "foreign address added"
	triggerStaticAddressDeleted  = "static address deleted"
	reconcilerStaticAddress      = "10.20.30.2/24"
	reconcilerFirmwareAddress    = "192.0.2.50/24"
	reconcilerConfiguredRoute    = "198.51.100.0/24"
)

func TestStaticReconcilerHelper(t *testing.T) {
	if os.Args[len(os.Args)-1] != staticReconcilerHelperMarker {
		return
	}
	link, err := netlink.LinkByName("wan-test")
	if err != nil {
		t.Fatal(err)
	}
	value := config.Config{WAN: config.WAN{Interface: "wan-test", StaticAddress: reconcilerStaticAddress, StaticRoutes: []string{reconcilerConfiguredRoute}}}
	addressing, err := value.WAN.Addressing()
	if err != nil {
		t.Fatal(err)
	}
	record, err := loadStaticRecord(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	application := &Daemon{StateDir: os.Getenv("UDM_IPTV_STATE_DIR")}
	failures, err := application.startStaticReconciler(t.Context(), value, addressing, claimedNetwork{link: link, static: record})
	if err != nil {
		t.Fatal(err)
	}
	causeAddressEvent(t, link, os.Getenv(staticReconcilerTrigger))
	_, _ = fmt.Fprintf(os.Stdout, "%s%s\n", staticReconcilerResult, waitAdoptionOrFailure(t, link, failures))
	os.Exit(0)
}

func causeAddressEvent(t *testing.T, link netlink.Link, trigger string) {
	t.Helper()
	switch trigger {
	case triggerForeignAddressAdded:
		if err := netlink.AddrAdd(link, mustAddress(t, reconcilerFirmwareAddress)); err != nil {
			t.Fatal(err)
		}
	case triggerStaticAddressDeleted:
		if err := netlink.AddrDel(link, mustAddress(t, reconcilerStaticAddress)); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown address event trigger %q", trigger)
	}
}

func waitAdoptionOrFailure(t *testing.T, link netlink.Link, failures <-chan error) string {
	t.Helper()
	deadline := time.After(daemonWait)
	for {
		select {
		case failure := <-failures:
			return failure.Error()
		case <-deadline:
			return "the reconciler neither adopted the route nor failed"
		case <-time.After(20 * time.Millisecond):
		}
		routes, err := netlink.RouteList(link, netlink.FAMILY_V4)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(routes, func(route netlink.Route) bool {
			return route.Dst != nil && route.Dst.String() == reconcilerConfiguredRoute && route.Protocol == netlink.RouteProtocol(200)
		}) {
			return staticReconcilerAdopted
		}
	}
}

func prepareUplinkWithAnUnmarkedRoute(t *testing.T, trigger string) {
	t.Helper()
	uplink := addUpLink(t, "wan-test")
	if trigger == triggerStaticAddressDeleted {
		for _, address := range []string{reconcilerFirmwareAddress, reconcilerStaticAddress} {
			if err := netlink.AddrAdd(uplink, mustAddress(t, address)); err != nil {
				t.Fatal(err)
			}
		}
	}
	unmarked := onLinkRoute(t, uplink, reconcilerConfiguredRoute)
	unmarked.Protocol = unix.RTPROT_BOOT
	if err := netlink.RouteAdd(&unmarked); err != nil {
		t.Fatal(err)
	}
}

func runStaticReconcilerHelper(t *testing.T, stateDir, trigger string) string {
	t.Helper()
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestStaticReconcilerHelper$", "--", staticReconcilerHelperMarker)
	command.Env = append(os.Environ(), "UDM_IPTV_STATE_DIR="+stateDir, staticReconcilerTrigger+"="+trigger)
	output, err := command.CombinedOutput()
	for line := range strings.Lines(string(output)) {
		if result, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), staticReconcilerResult); ok {
			return result
		}
	}
	t.Fatalf("reconciler helper reported no result (%v)\n%s", err, output)

	return ""
}

func TestStaticReconcilerAdoptsUnmarkedRoutesBeforeTheFirstStartWritesItsMarker(t *testing.T) {
	for _, trigger := range []string{triggerForeignAddressAdded, triggerStaticAddressDeleted} {
		t.Run(trigger, func(t *testing.T) {
			enterPrivateRuntime(t)
			prepareUplinkWithAnUnmarkedRoute(t, trigger)
			if result := runStaticReconcilerHelper(t, t.TempDir(), trigger); result != staticReconcilerAdopted {
				t.Fatalf("reconciler before the first start's marker: %s", result)
			}
		})
	}
}

func TestStaticReconcilerRefusesUnmarkedRoutesAfterTheFirstStartWroteItsMarker(t *testing.T) {
	for _, trigger := range []string{triggerForeignAddressAdded, triggerStaticAddressDeleted} {
		t.Run(trigger, func(t *testing.T) {
			enterPrivateRuntime(t)
			prepareUplinkWithAnUnmarkedRoute(t, trigger)
			stateDir := t.TempDir()
			if err := atomicfile.Write(filepath.Join(stateDir, network.StaticRoutesOwnedFile), []byte{}, filemode.PrivateFile); err != nil {
				t.Fatal(err)
			}
			result := runStaticReconcilerHelper(t, stateDir, trigger)
			if !strings.Contains(result, "configured route collides with a route this program did not install") {
				t.Fatalf("reconciler after the first start's marker: %s", result)
			}
		})
	}
}

func TestStaticReconcilerStopsItsNetlinkAddressReaderAfterTheRecordIsReleased(t *testing.T) {
	enterPrivateRuntime(t)
	link := addUpLink(t, "wan-test")
	value := config.Config{WAN: config.WAN{Interface: "wan-test", StaticAddress: reconcilerStaticAddress, StaticRoutes: []string{reconcilerConfiguredRoute}}}
	addressing, err := value.WAN.Addressing()
	if err != nil {
		t.Fatal(err)
	}
	record, err := loadStaticRecord(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := record.release(func(*network.StaticOwnership) error { return nil }); err != nil {
		t.Fatal(err)
	}
	readersBeforeTheReconcilerStarts := countNetlinkAddressReaderGoroutines()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if _, err := (&Daemon{StateDir: t.TempDir()}).startStaticReconciler(ctx, value, addressing, claimedNetwork{link: link, static: record}); err != nil {
		t.Fatal(err)
	}
	for range 4 * addressUpdateBuffer {
		if err := netlink.AddrAdd(link, mustAddress(t, reconcilerFirmwareAddress)); err != nil {
			t.Fatal(err)
		}
		if err := netlink.AddrDel(link, mustAddress(t, reconcilerFirmwareAddress)); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	deadline := time.Now().Add(daemonWait)
	for countNetlinkAddressReaderGoroutines() != readersBeforeTheReconcilerStarts {
		if time.Now().After(deadline) {
			t.Fatalf("%d netlink address readers outlived the reconciler, want %d", countNetlinkAddressReaderGoroutines(), readersBeforeTheReconcilerStarts)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func countNetlinkAddressReaderGoroutines() int {
	return countNetlinkReaderGoroutines("addrSubscribeAt")
}

func countNetlinkReaderGoroutines(subscription string) int {
	stacks := make([]byte, 1<<20)
	stacks = stacks[:runtime.Stack(stacks, true)]

	return bytes.Count(stacks, []byte("github.com/vishvananda/netlink."+subscription+".func"))
}

func installTheConfiguredRouteOnTheReconcilerUplink(t *testing.T, link netlink.Link) (config.Config, *staticRecord) {
	t.Helper()
	value := config.Config{WAN: config.WAN{Interface: "wan-test", StaticRoutes: []string{reconcilerConfiguredRoute}}}
	record, err := loadStaticRecord(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := record.change(func(ownership *network.StaticOwnership) error {
		return network.ApplyStaticRoutes(value, link, false, ownership)
	}); err != nil {
		t.Fatal(err)
	}

	return value, record
}

func stateDirAfterTheFirstStart(t *testing.T) string {
	t.Helper()
	stateDir := t.TempDir()
	if err := atomicfile.Write(filepath.Join(stateDir, network.StaticRoutesOwnedFile), []byte{}, filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}

	return stateDir
}

// Netlink calls from goroutines off the locked test thread reach the host network namespace.
func reconcileLinkUpdatesOnTheLockedTestThread(t *testing.T, value config.Config, link netlink.Link, record *staticRecord, updates ...netlink.LinkUpdate) error {
	t.Helper()

	return reconcileOnTheLockedTestThread(t, value, link, record, func(cancel context.CancelFunc, returned <-chan struct{}) staticNetworkChanges {
		return staticNetworkChanges{links: feedTheReconcilerAndCancelAfterTheLastUpdate(cancel, returned, append(updates, syntheticLinkUpdate(unix.RTM_NEWLINK, 0, 0)))}
	})
}

func reconcileAddressUpdatesOnTheLockedTestThread(t *testing.T, value config.Config, link netlink.Link, record *staticRecord, updates ...netlink.AddrUpdate) error {
	t.Helper()

	return reconcileOnTheLockedTestThread(t, value, link, record, func(cancel context.CancelFunc, returned <-chan struct{}) staticNetworkChanges {
		return staticNetworkChanges{addresses: feedTheReconcilerAndCancelAfterTheLastUpdate(cancel, returned, append(updates, netlink.AddrUpdate{}))}
	})
}

func reconcileOnTheLockedTestThread(t *testing.T, value config.Config, link netlink.Link, record *staticRecord, feed func(cancel context.CancelFunc, returned <-chan struct{}) staticNetworkChanges) error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	returned := make(chan struct{})
	changes := feed(cancel, returned)
	failures := make(chan error, 1)
	(&Daemon{StateDir: stateDirAfterTheFirstStart(t)}).restoreStaticNetwork(ctx, value, config.Addressing{}, claimedNetwork{link: link, static: record}, changes, failures)
	close(returned)
	select {
	case err := <-failures:
		return err
	default:
		return nil
	}
}

func feedTheReconcilerAndCancelAfterTheLastUpdate[Update any](cancel context.CancelFunc, returned <-chan struct{}, updates []Update) <-chan Update {
	feed := make(chan Update)
	go func() {
		defer cancel()
		for _, update := range updates {
			select {
			case feed <- update:
			case <-returned:
				return
			}
		}
	}()

	return feed
}

func addressUpdateAnnouncingAnAddedAddress(t *testing.T, link netlink.Link, address string) netlink.AddrUpdate {
	t.Helper()

	return netlink.AddrUpdate{LinkAddress: *mustAddress(t, address).IPNet, LinkIndex: link.Attrs().Index, NewAddr: true}
}

func linkUpdateAnnouncingTheLinkCameUp(link netlink.Link) netlink.LinkUpdate {
	return syntheticLinkUpdate(unix.RTM_NEWLINK, link.Attrs().Index, net.FlagUp)
}

func configuredRoutesOnTheLink(t *testing.T, link netlink.Link) []netlink.Route {
	t.Helper()
	routes, err := netlink.RouteList(link, netlink.FAMILY_V4)
	if err != nil {
		t.Fatal(err)
	}

	return slices.DeleteFunc(routes, func(route netlink.Route) bool {
		return route.Dst == nil || route.Dst.String() != reconcilerConfiguredRoute
	})
}

func TestStaticReconcilerLeavesTheInstalledRouteWhenTheLinkComesUp(t *testing.T) {
	enterPrivateRuntime(t)
	link := addUpLink(t, "wan-test")
	value, record := installTheConfiguredRouteOnTheReconcilerUplink(t, link)
	before := configuredRoutesOnTheLink(t, link)

	if err := reconcileLinkUpdatesOnTheLockedTestThread(t, value, link, record, linkUpdateAnnouncingTheLinkCameUp(link)); err != nil {
		t.Fatal(err)
	}
	after := configuredRoutesOnTheLink(t, link)
	if len(before) != 1 || len(after) != 1 || after[0].Protocol != before[0].Protocol || !slices.ContainsFunc(record.ownership.Routes, func(route netlink.Route) bool { return route.Dst.String() == reconcilerConfiguredRoute }) {
		t.Fatalf("configured routes %v before the link update, %v after, ownership %v", before, after, record.ownership.Routes)
	}
}

func TestStaticReconcilerReportsARefusedRouteWhenTheLinkComesUp(t *testing.T) {
	enterPrivateRuntime(t)
	link := addUpLink(t, "wan-test")
	value, record := installTheConfiguredRouteOnTheReconcilerUplink(t, link)
	if err := netlink.LinkSetDown(link); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatal(err)
	}
	unmarked := onLinkRoute(t, link, reconcilerConfiguredRoute)
	unmarked.Protocol = unix.RTPROT_BOOT
	if err := netlink.RouteAdd(&unmarked); err != nil {
		t.Fatal(err)
	}

	err := reconcileLinkUpdatesOnTheLockedTestThread(t, value, link, record, linkUpdateAnnouncingTheLinkCameUp(link))
	if err == nil || !strings.Contains(err.Error(), "configured route collides with a route this program did not install") {
		t.Fatalf("reconciler beside an unmarked route after the first start: %v", err)
	}
}

func TestStaticReconcilerWaitsForTheNextUpWhileTheLinkStaysDown(t *testing.T) {
	enterPrivateRuntime(t)
	link := addUpLink(t, "wan-test")
	value, record := installTheConfiguredRouteOnTheReconcilerUplink(t, link)
	if err := netlink.LinkSetDown(link); err != nil {
		t.Fatal(err)
	}
	assertRoute(t, link, reconcilerConfiguredRoute, false)

	if err := reconcileLinkUpdatesOnTheLockedTestThread(t, value, link, record, syntheticLinkUpdate(unix.RTM_NEWLINK, link.Attrs().Index, 0), linkUpdateAnnouncingTheLinkCameUp(link)); err != nil {
		t.Fatalf("reconciler of a link that went down again after its up: %v", err)
	}
	assertRoute(t, link, reconcilerConfiguredRoute, false)
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatal(err)
	}
	if err := reconcileLinkUpdatesOnTheLockedTestThread(t, value, link, record, linkUpdateAnnouncingTheLinkCameUp(link)); err != nil {
		t.Fatal(err)
	}
	assertRoute(t, link, reconcilerConfiguredRoute, true)
}

func TestStaticReconcilerWaitsForTheNextUpAfterAnAddressArrivesOnADownLink(t *testing.T) {
	enterPrivateRuntime(t)
	link := addUpLink(t, "wan-test")
	value, record := installTheConfiguredRouteOnTheReconcilerUplink(t, link)
	setLinkDownAndAssertTheConfiguredRouteIsGone(t, link)

	if err := reconcileAddressUpdatesOnTheLockedTestThread(t, value, link, record, addressUpdateAnnouncingAnAddedAddress(t, link, reconcilerFirmwareAddress)); err != nil {
		t.Fatalf("reconciler of an address added to a down link: %v", err)
	}
	assertRoute(t, link, reconcilerConfiguredRoute, false)
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatal(err)
	}
	if err := reconcileLinkUpdatesOnTheLockedTestThread(t, value, link, record, linkUpdateAnnouncingTheLinkCameUp(link)); err != nil {
		t.Fatal(err)
	}
	assertRoute(t, link, reconcilerConfiguredRoute, true)
}

func TestStaticReconcilerOfAReleasedRecordStopsItsNetlinkReadersAfterALinkFlap(t *testing.T) {
	enterPrivateRuntime(t)
	link := addUpLink(t, "wan-test")
	value, record := installTheConfiguredRouteOnTheReconcilerUplink(t, link)
	if err := record.release(func(ownership *network.StaticOwnership) error { return network.RemoveStatic(link, ownership) }); err != nil {
		t.Fatal(err)
	}
	addressReaders, linkReaders := countNetlinkAddressReaderGoroutines(), countNetlinkReaderGoroutines("linkSubscribeAt")
	if _, err := (&Daemon{StateDir: stateDirAfterTheFirstStart(t)}).startStaticReconciler(t.Context(), value, config.Addressing{}, claimedNetwork{link: link, static: record}); err != nil {
		t.Fatal(err)
	}
	for range 4 * linkUpdateBuffer {
		if err := netlink.LinkSetDown(link); err != nil {
			t.Fatal(err)
		}
		if err := netlink.LinkSetUp(link); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(daemonWait)
	for countNetlinkAddressReaderGoroutines() != addressReaders || countNetlinkReaderGoroutines("linkSubscribeAt") != linkReaders {
		if time.Now().After(deadline) {
			t.Fatalf("netlink readers outlived the reconciler of a released static network: %d address, %d link, want %d and %d",
				countNetlinkAddressReaderGoroutines(), countNetlinkReaderGoroutines("linkSubscribeAt"), addressReaders, linkReaders)
		}
		time.Sleep(20 * time.Millisecond)
	}
	assertRoute(t, link, reconcilerConfiguredRoute, false)
}

func waitAddresses(t *testing.T, link netlink.Link, want []string) {
	t.Helper()
	deadline := time.Now().Add(daemonWait)
	var present []string
	for time.Now().Before(deadline) {
		addresses, err := netlink.AddrList(link, netlink.FAMILY_V4)
		if err != nil {
			t.Fatal(err)
		}
		present = present[:0]
		for _, address := range addresses {
			present = append(present, address.IPNet.String())
		}
		if slices.Equal(present, want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("addresses on %s: %v, want %v", link.Attrs().Name, present, want)
}

// A DHCP deconfig removes the last address of the uplink, and Linux removes
// the configured routes with it. The daemon installs them again when the next
// lease brings an address back.
func TestStaticRoutesReturnWithTheDHCPLease(t *testing.T) {
	enterPrivateRuntime(t)
	uplink := addUpLink(t, "wan-test")
	configPath, stateDir := dhcpDaemonFixture(t)

	process := startDaemon(t, configPath, stateDir)
	waitProxyStarted(t, process)
	lease := mustAddress(t, dhcpDaemonFixtureLeaseAddress)
	assertRoute(t, uplink, "198.51.100.0/24", true)
	if err := netlink.AddrDel(uplink, lease); err != nil {
		t.Fatal(err)
	}
	assertRoute(t, uplink, "198.51.100.0/24", false)
	if err := netlink.AddrAdd(uplink, lease); err != nil {
		t.Fatal(err)
	}
	waitForTheConfiguredRoute(t, uplink)
	stopStaticDaemon(t, process)
}

func TestStaticRoutesReturnAfterTheUplinkGoesDownAndUpBeforeTheDHCPLease(t *testing.T) {
	for name, flapTheLinkAndReleaseTheLease := range map[string]func(t *testing.T, uplink netlink.Link, releaseTheLease func()){
		"the link comes up before the client adds its address": func(t *testing.T, uplink netlink.Link, releaseTheLease func()) {
			t.Helper()
			setLinkDownAndAssertTheConfiguredRouteIsGone(t, uplink)
			if err := netlink.LinkSetUp(uplink); err != nil {
				t.Fatal(err)
			}
			releaseTheLease()
		},
		"the client adds its address while the link is down": func(t *testing.T, uplink netlink.Link, releaseTheLease func()) {
			t.Helper()
			setLinkDownAndAssertTheConfiguredRouteIsGone(t, uplink)
			releaseTheLease()
			waitAddresses(t, uplink, []string{dhcpDaemonFixtureLeaseAddress})
			if err := netlink.LinkSetUp(uplink); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			enterPrivateRuntime(t)
			uplink := addUpLink(t, "wan-test")
			configPath, stateDir, releaseTheLease := dhcpDaemonFixtureThatHoldsTheLeaseUntilReleased(t)

			process := startDaemon(t, configPath, stateDir)
			waitAcquiring(t, process, "wan-test")
			assertRoute(t, uplink, reconcilerConfiguredRoute, true)
			flapTheLinkAndReleaseTheLease(t, uplink, releaseTheLease)
			waitProxyStarted(t, process)
			waitForTheConfiguredRoute(t, uplink)

			stopStaticDaemon(t, process)
			assertRoute(t, uplink, reconcilerConfiguredRoute, false)
		})
	}
}

const (
	dhcpConnectionHelperMarker            = "process-dhcp-connection"
	dhcpConnectionFailure                 = "UDM_IPTV_TEST_DHCP_CONNECTION_FAILURE"
	dhcpConnectionResult                  = "DHCP_CONNECTION_RESULT "
	dhcpConnectionReadersStopped          = "the reconciler stopped its netlink readers"
	dhcpConnectionFailureClientExits      = "the DHCP client exits before its lease"
	dhcpConnectionFailureLeaseWatchRefuse = "the lease watch subscription is refused"
)

var errTheTestRefusedTheLeaseWatchSubscription = errors.New("the test refused the lease watch subscription")

func TestDHCPConnectionHelper(t *testing.T) {
	if os.Args[len(os.Args)-1] != dhcpConnectionHelperMarker {
		return
	}
	_, _ = fmt.Fprintf(os.Stdout, "%s%s\n", dhcpConnectionResult, startADHCPConnectionThatFailsAndCountItsNetlinkReaders(t, os.Getenv(dhcpConnectionFailure)))
	os.Exit(0)
}

func startADHCPConnectionThatFailsAndCountItsNetlinkReaders(t *testing.T, failure string) string {
	t.Helper()
	value, addressing, claimed := claimTheNetworkOfTheDHCPConnectionHelper(t)
	subscribers := dhcpConnectionSubscribers{staticNetwork: kernelStaticNetworkSubscribers(), leaseAddresses: netlink.AddrSubscribeWithOptions}
	want := errProcessExited
	if failure == dhcpConnectionFailureLeaseWatchRefuse {
		subscribers.leaseAddresses = func(chan<- netlink.AddrUpdate, <-chan struct{}, netlink.AddrSubscribeOptions) error {
			return errTheTestRefusedTheLeaseWatchSubscription
		}
		want = errTheTestRefusedTheLeaseWatchSubscription
	}
	addressReaders, linkReaders := countNetlinkAddressReaderGoroutines(), countNetlinkReaderGoroutines("linkSubscribeAt")
	application := &Daemon{StateDir: os.Getenv("UDM_IPTV_STATE_DIR"), Out: os.Stderr, Err: os.Stderr}
	dhcp, _, err := application.startDHCPConnectionThrough(t.Context(), subscribers, value, addressing, claimed)
	if stopErr := dhcp.stop(); stopErr != nil {
		return fmt.Sprintf("stop the DHCP client: %v", stopErr)
	}
	if !errors.Is(err, want) {
		return fmt.Sprintf("DHCP connection start returned %v, want %v", err, want)
	}

	return waitForTheNetlinkReaderCounts(addressReaders, linkReaders)
}

func claimTheNetworkOfTheDHCPConnectionHelper(t *testing.T) (config.Config, config.Addressing, claimedNetwork) {
	t.Helper()
	value, err := config.Load(os.Getenv("UDM_IPTV_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	addressing, err := value.WAN.Addressing()
	if err != nil {
		t.Fatal(err)
	}
	link, err := netlink.LinkByName(network.Target(value))
	if err != nil {
		t.Fatal(err)
	}
	record, err := loadStaticRecord(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(runtimeDir, filemode.PrivateDir); err != nil {
		t.Fatal(err)
	}

	return value, addressing, claimedNetwork{link: link, owner: Owner{Token: "dhcp-connection-test"}, static: record}
}

func waitForTheNetlinkReaderCounts(addressReaders, linkReaders int) string {
	deadline := time.Now().Add(daemonWait)
	for countNetlinkAddressReaderGoroutines() != addressReaders || countNetlinkReaderGoroutines("linkSubscribeAt") != linkReaders {
		if time.Now().After(deadline) {
			return fmt.Sprintf("netlink readers outlived the failed DHCP connection start: %d address, %d link, want %d and %d",
				countNetlinkAddressReaderGoroutines(), countNetlinkReaderGoroutines("linkSubscribeAt"), addressReaders, linkReaders)
		}
		time.Sleep(20 * time.Millisecond)
	}

	return dhcpConnectionReadersStopped
}

func TestDHCPConnectionStopsTheStaticRouteReconcilerWhenItsStartFails(t *testing.T) {
	for _, failure := range []string{dhcpConnectionFailureClientExits, dhcpConnectionFailureLeaseWatchRefuse} {
		t.Run(failure, func(t *testing.T) {
			enterPrivateRuntime(t)
			addUpLink(t, "wan-test")
			configPath, stateDir := dhcpDaemonFixture(t)
			if failure == dhcpConnectionFailureClientExits {
				if err := atomicfile.Write(filepath.Join(stateDir, "stand-ins", "udhcpc"), []byte("#!/bin/sh\nexit 1\n"), filemode.PrivateExecutable); err != nil {
					t.Fatal(err)
				}
			}
			command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDHCPConnectionHelper$", "--", dhcpConnectionHelperMarker)
			command.Env = append(os.Environ(), "UDM_IPTV_CONFIG="+configPath, "UDM_IPTV_STATE_DIR="+stateDir, dhcpConnectionFailure+"="+failure)
			output, err := command.CombinedOutput()
			for line := range strings.Lines(string(output)) {
				if result, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), dhcpConnectionResult); ok {
					if result != dhcpConnectionReadersStopped {
						t.Fatalf("%s\n%s", result, output)
					}

					return
				}
			}
			t.Fatalf("DHCP connection helper reported no result (%v)\n%s", err, output)
		})
	}
}

func setLinkDownAndAssertTheConfiguredRouteIsGone(t *testing.T, link netlink.Link) {
	t.Helper()
	if err := netlink.LinkSetDown(link); err != nil {
		t.Fatal(err)
	}
	assertRoute(t, link, reconcilerConfiguredRoute, false)
}

func dhcpDaemonFixtureThatHoldsTheLeaseUntilReleased(t *testing.T) (string, string, func()) {
	t.Helper()
	release := filepath.Join(t.TempDir(), "release-the-lease")
	configPath, stateDir := dhcpDaemonFixtureWithAShellStepBeforeTheLease(t, fmt.Sprintf("until [ -e %s ]\ndo\n\tsleep 0.02\ndone", release))

	return configPath, stateDir, func() {
		if err := atomicfile.Write(release, []byte{}, filemode.PrivateFile); err != nil {
			t.Fatal(err)
		}
	}
}

// dhcpDaemonFixture configures DHCP on the untagged uplink wan-test with one
// configured route. Its udhcpc stand-in puts dhcpDaemonFixtureLeaseAddress on
// the uplink and writes the lease file the DHCP hook would write.
func dhcpDaemonFixture(t *testing.T) (string, string) {
	t.Helper()

	return dhcpDaemonFixtureWithAShellStepBeforeTheLease(t, "")
}

func dhcpDaemonFixtureWithAShellStepBeforeTheLease(t *testing.T, stepBeforeTheLease string) (string, string) {
	t.Helper()
	configPath, stateDir, _ := daemonFixture(t)
	value, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	value.WAN.VLAN = 0
	value.WAN.StaticRoutes = []string{"198.51.100.0/24"}
	if err := config.Save(configPath, value); err != nil {
		t.Fatal(err)
	}
	target := network.Target(value)
	managed := mustAddress(t, dhcpDaemonFixtureLeaseAddress)
	data, err := json.Marshal(LeaseState{Owner: "OWNER", Applied: true, Lease: network.Lease{Action: "bound", Interface: target, ManagedAddresses: []netlink.Addr{*managed}}})
	if err != nil {
		t.Fatal(err)
	}
	template := filepath.Join(stateDir, "lease.template")
	if err := atomicfile.Write(template, data, filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}
	udhcpc := fmt.Sprintf("#!/bin/sh\necho %s\n%s\nip addr add %s dev %s\nsed \"s/OWNER/$%s/\" %s > %s\nexec sleep 60\n", daemonAcquiring, stepBeforeTheLease, dhcpDaemonFixtureLeaseAddress, target, OwnerEnvironment, template, leaseStatePath)
	for name, script := range map[string]string{
		"udhcpc":              udhcpc,
		config.ProxyImproxy:   "#!/bin/sh\nexec sleep 60\n",
		config.ProxyIgmpproxy: "#!/bin/sh\nexec sleep 60\n",
		"iptables":            "#!/bin/sh\n[ \"$1\" = --version ] && echo 'iptables v1.8.10'\nexit 0\n",
	} {
		if err := atomicfile.Write(filepath.Join(stateDir, "stand-ins", name), []byte(script), filemode.PrivateExecutable); err != nil {
			t.Fatal(err)
		}
	}

	return configPath, stateDir
}

// addUpLink adds a veth pair and brings both ends up, so name has a carrier.
func addUpLink(t *testing.T, name string) netlink.Link {
	t.Helper()
	peer := name + "-peer"
	if err := netlink.LinkAdd(&netlink.Veth{Name: name, PeerName: peer}); err != nil {
		t.Fatal(err)
	}
	var link netlink.Link
	for _, end := range []string{peer, name} {
		found, err := netlink.LinkByName(end)
		if err != nil {
			t.Fatal(err)
		}
		if err := netlink.LinkSetUp(found); err != nil {
			t.Fatal(err)
		}
		link = found
	}

	return link
}

func mustAddress(t *testing.T, value string) *netlink.Addr {
	t.Helper()
	address, err := netlink.ParseAddr(value)
	if err != nil {
		t.Fatal(err)
	}

	return address
}

func onLinkRoute(t *testing.T, link netlink.Link, destination string) netlink.Route {
	t.Helper()
	_, prefix, err := net.ParseCIDR(destination)
	if err != nil {
		t.Fatal(err)
	}

	return netlink.Route{LinkIndex: link.Attrs().Index, Dst: prefix, Scope: netlink.SCOPE_LINK}
}

// staticDaemonFixture configures an untagged uplink on wan-test with one
// configured route and the given static address. An empty address leaves the
// addressing to the test.
func staticDaemonFixture(t *testing.T, address string) (string, string) {
	t.Helper()
	configPath, stateDir, _ := daemonFixture(t)
	for name, script := range map[string]string{
		config.ProxyImproxy:   "#!/bin/sh\nexec sleep 60\n",
		config.ProxyIgmpproxy: "#!/bin/sh\nexec sleep 60\n",
		"iptables":            "#!/bin/sh\n[ \"$1\" = --version ] && echo 'iptables v1.8.10'\nexit 0\n",
	} {
		if err := atomicfile.Write(filepath.Join(stateDir, "stand-ins", name), []byte(script), filemode.PrivateExecutable); err != nil {
			t.Fatal(err)
		}
	}
	value, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	value.WAN.VLAN, value.WAN.DHCP, value.WAN.DHCPOptions = 0, false, nil
	value.WAN.StaticAddress = address
	value.WAN.StaticRoutes = []string{"198.51.100.0/24"}
	if err := config.Save(configPath, value); err != nil {
		t.Fatal(err)
	}

	return configPath, stateDir
}

func waitProxyStarted(t *testing.T, process *daemonProcess) {
	t.Helper()
	deadline := time.Now().Add(daemonWait)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(runtimeStatePath); err == nil {
			return
		}
		select {
		case <-process.done:
			t.Fatalf("daemon ended before starting the proxy: %s (%v)\n%s", process.result, process.waitErr, process.stderr)
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatalf("daemon did not start the proxy\n%s", process.stderr)
}

func stopStaticDaemon(t *testing.T, process *daemonProcess) {
	t.Helper()
	if err := process.command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if result := waitReturned(t, process); result != "<nil>" {
		t.Fatalf("stopped daemon returned %q\n%s", result, process.stderr)
	}
}

func assertAddress(t *testing.T, link netlink.Link, value string, want bool) {
	t.Helper()
	addresses, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, address := range addresses {
		found = found || address.IPNet.String() == value
	}
	if found != want {
		t.Fatalf("%s on %s: %t, want %t (%v)", value, link.Attrs().Name, found, want, addresses)
	}
}

func hasRoute(t *testing.T, link netlink.Link, destination string) bool {
	t.Helper()
	routes, err := netlink.RouteList(link, netlink.FAMILY_V4)
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range routes {
		if route.Dst != nil && route.Dst.String() == destination {
			return true
		}
	}

	return false
}

func assertRoute(t *testing.T, link netlink.Link, destination string, want bool) {
	t.Helper()
	if found := hasRoute(t, link, destination); found != want {
		t.Fatalf("route %s on %s: %t, want %t", destination, link.Attrs().Name, found, want)
	}
}

func waitForTheConfiguredRoute(t *testing.T, link netlink.Link) {
	t.Helper()
	deadline := time.Now().Add(daemonWait)
	for time.Now().Before(deadline) {
		if hasRoute(t, link, reconcilerConfiguredRoute) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("route %s did not return to %s", reconcilerConfiguredRoute, link.Attrs().Name)
}

func assertOwnedBy(t *testing.T, process *daemonProcess, created netlink.Link) Owner {
	t.Helper()
	owner, err := ReadOwner()
	if err != nil {
		t.Fatal(err)
	}
	pid := process.command.Process.Pid
	if owner.PID != pid || owner.LinkIndex != created.Attrs().Index || owner.Interface != created.Attrs().Name {
		t.Fatalf("owner record %+v; run PID %d created %s index %d", owner, pid, created.Attrs().Name, created.Attrs().Index)
	}

	return owner
}

func assertRefused(t *testing.T, refused, holder *daemonProcess) {
	t.Helper()
	pid := holder.command.Process.Pid
	result := waitReturned(t, refused)
	if !strings.Contains(result, errDaemonRunning.Error()) || !strings.Contains(result, fmt.Sprintf("PID %d", pid)) {
		t.Fatalf("second run ended with %q; expected refusal naming PID %d", result, pid)
	}
	if err := holder.command.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("owning run did not survive the refused run: %v", err)
	}
}

func assertReleased(t *testing.T, target string) {
	t.Helper()
	if _, err := netlink.LinkByName(target); err == nil {
		t.Fatal("the owning run's shutdown left its VLAN")
	}
	if _, err := ReadOwner(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owner record after shutdown: %v", err)
	}
}

// enterPrivateRuntime moves the test thread into private network and mount
// namespaces with an empty tmpfs on /run. Children fork from that thread and
// inherit them. The thread stays locked and dies with the test goroutine.
func enterPrivateRuntime(t *testing.T) {
	t.Helper()
	runtime.LockOSThread()
	if err := unix.Unshare(unix.CLONE_NEWNET | unix.CLONE_NEWNS); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("tmpfs", "/run", "tmpfs", 0, ""); err != nil {
		t.Fatal(err)
	}
	loopback, err := netlink.LinkByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(loopback); err != nil {
		t.Fatal(err)
	}
}

func daemonFixture(t *testing.T) (string, string, string) {
	t.Helper()
	stateDir := t.TempDir()
	binaries := filepath.Join(stateDir, "stand-ins")
	for path, script := range map[string]string{
		filepath.Join(binaries, "udhcpc"):             "#!/bin/sh\necho " + daemonAcquiring + "\nexec sleep 60\n",
		filepath.Join(binaries, "iptables"):           "#!/bin/sh\nexit 0\n",
		filepath.Join(stateDir, "bin", "udhcpc-hook"): "#!/bin/sh\nexit 0\n",
	} {
		if err := atomicfile.Write(path, []byte(script), filemode.PrivateExecutable); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binaries+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NOTIFY_SOCKET", "")
	value := config.DefaultKPN()
	value.WAN.Interface = "wan-test"
	value.WAN.NATDestinations = nil
	value.LAN.Interfaces = []string{"lo"}
	value.Telemetry = config.Telemetry{}
	configPath := filepath.Join(stateDir, "config.json")
	if err := config.Save(configPath, value); err != nil {
		t.Fatal(err)
	}

	return configPath, stateDir, network.Target(value)
}

func startDaemon(t *testing.T, configPath, stateDir string) *daemonProcess {
	t.Helper()
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDaemonHelper$", "--", daemonHelperMarker)
	command.Env = append(os.Environ(), "UDM_IPTV_CONFIG="+configPath, "UDM_IPTV_STATE_DIR="+stateDir)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	process := &daemonProcess{command: command, acquiring: make(chan struct{}), done: make(chan struct{}), stderr: new(bytes.Buffer)}
	command.Stderr = process.stderr
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	go process.follow(stdout)
	t.Cleanup(func() {
		select {
		case <-process.done:
			return
		default:
		}
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		<-process.done
	})

	return process
}

func (process *daemonProcess) follow(stdout io.Reader) {
	defer close(process.done)
	scanner := bufio.NewScanner(stdout)
	acquiring := false
	for scanner.Scan() {
		line := scanner.Text()
		if line == daemonAcquiring && !acquiring {
			acquiring = true
			close(process.acquiring)
		}
		if rest, ok := strings.CutPrefix(line, daemonReturned); ok {
			process.result = rest
		}
	}
	if err := scanner.Err(); err != nil {
		process.result = "daemon stdout unreadable: " + err.Error()
	}
	_, _ = io.Copy(io.Discard, stdout)
	process.waitErr = process.command.Wait()
}

func waitAcquiring(t *testing.T, process *daemonProcess, target string) netlink.Link {
	t.Helper()
	select {
	case <-process.acquiring:
	case <-process.done:
		t.Fatalf("daemon ended before acquiring DHCP: %s (%v)\n%s", process.result, process.waitErr, process.stderr)
	case <-time.After(daemonWait):
		t.Fatalf("daemon did not start its DHCP client\n%s", process.stderr)
	}
	link, err := netlink.LinkByName(target)
	if err != nil {
		t.Fatal(err)
	}

	return link
}

func waitReturned(t *testing.T, process *daemonProcess) string {
	t.Helper()
	select {
	case <-process.done:
	case <-time.After(daemonWait):
		t.Fatalf("daemon did not end\n%s", process.stderr)
	}

	return process.result
}

func stopDaemon(t *testing.T, process *daemonProcess) {
	t.Helper()
	if err := process.command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	result := waitReturned(t, process)
	if !strings.Contains(result, context.Canceled.Error()) {
		t.Fatalf("stopped daemon returned %q\n%s", result, process.stderr)
	}
}

func assertLinkIndex(t *testing.T, name string, index int) {
	t.Helper()
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatalf("%s is gone: %v", name, err)
	}
	if link.Attrs().Index != index {
		t.Fatalf("%s is index %d; the owning run created %d", name, link.Attrs().Index, index)
	}
}
