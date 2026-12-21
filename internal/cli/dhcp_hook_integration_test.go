//go:build linux && integration

package cli

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/filemode"
	"github.com/kjanat/udm-iptv/internal/service"
)

const (
	daemonRunHelperProcessMarker = "process-daemon-run"
	dhcpHookHelperProcessMarker  = "process-dhcp-hook"
	daemonProcessWaitTimeout     = 10 * time.Second
	processStatePoll             = 20 * time.Millisecond
	procLocksPIDField            = 5
	stalenessTestUplinkName      = "wan-test"
	owningRunLeaseAddress        = "192.0.2.60/24"
	owningRunLeaseRoute          = "203.0.113.0/24"
	replacementLeaseAddress      = "192.0.2.61/24"
	replacementLeaseRoute        = "198.18.0.0/15"
)

func TestDaemonRunHelperProcess(t *testing.T) {
	if os.Args[len(os.Args)-1] != daemonRunHelperProcessMarker {
		return
	}
	daemon := &service.Daemon{ConfigPath: os.Getenv("UDM_IPTV_CONFIG"), StateDir: os.Getenv("UDM_IPTV_STATE_DIR"), Out: os.Stdout, Err: os.Stderr}
	if err := daemon.Run(t.Context()); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestDHCPHookHelperProcess(_ *testing.T) {
	if len(os.Args) < 2 || os.Args[len(os.Args)-2] != dhcpHookHelperProcessMarker {
		return
	}
	os.Args = []string{"udhcpc-hook", "dhcp-hook", os.Args[len(os.Args)-1]}
	if err := Execute("integration"); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

type daemonRunProcess struct {
	command *exec.Cmd
	done    chan struct{}
	output  *bytes.Buffer
	waitErr error
}

func TestDelayedDHCPHookOfAnEarlierDaemonRunLeavesTheOwningRunsLeaseUntouched(t *testing.T) {
	enterPrivateNetworkAndRuntimeNamespaces(t)
	uplink := addVethUplinkWithCarrier(t, stalenessTestUplinkName)
	configPath, stateDir := writeDHCPDaemonFixtureWithTheRealHook(t)
	hook := udhcpcHookInvocation{hookPath: filepath.Join(stateDir, "bin", "udhcpc-hook"), configPath: configPath, stateDir: stateDir}

	earlierRun := startDaemonRunProcess(t, configPath, stateDir)
	waitDaemonRunStartedProxy(t, earlierRun)
	earlierOwner := readDaemonRunOwner(t)
	stopDaemonRunProcess(t, earlierRun)

	owningRun := startDaemonRunProcess(t, configPath, stateDir)
	waitDaemonRunStartedProxy(t, owningRun)
	owningOwner := readDaemonRunOwner(t)
	if owningOwner.Token == earlierOwner.Token {
		t.Fatalf("both daemon runs hold token %q", owningOwner.Token)
	}
	owningLease := readAppliedLeaseStateOfRun(t, owningOwner.Token)
	assertUplinkLease(t, uplink, owningRunLeaseAddress, owningRunLeaseRoute)

	assertDelayedHooksOfTheEarlierRunChangeNothing(t, uplink, hook, earlierOwner.Token, owningLease)
	assertHooksOfTheOwningRunStillApply(t, uplink, hook, owningOwner.Token)

	stopDaemonRunProcess(t, owningRun)
}

func TestDHCPHookPastItsOwnershipCheckFinishesBeforeTheNextDaemonRunClaimsTheNetwork(t *testing.T) {
	enterPrivateNetworkAndRuntimeNamespaces(t)
	uplink := addVethUplinkWithCarrier(t, stalenessTestUplinkName)
	configPath, stateDir := writeDHCPDaemonFixtureWithTheRealHook(t)
	hook := udhcpcHookInvocation{hookPath: filepath.Join(stateDir, "bin", "udhcpc-hook"), configPath: configPath, stateDir: stateDir}

	stoppingRun := startDaemonRunProcess(t, configPath, stateDir)
	waitDaemonRunStartedProxy(t, stoppingRun)
	pausedHook := hook.startPausedAfterItsOwnershipCheck(t, readDaemonRunOwner(t).Token, "renew", replacementLeaseVariables())

	signalDaemonRunToStop(t, stoppingRun)
	var nextRun *daemonRunProcess
	if waitDaemonRunEndedOrWaitingForAFileLock(t, stoppingRun) {
		nextRun = startDaemonRunProcess(t, configPath, stateDir)
		waitDaemonRunStartedProxy(t, nextRun)
	}
	pausedHook.resumeAndWaitEnded(t)
	waitDaemonRunEnded(t, stoppingRun)
	if nextRun == nil {
		nextRun = startDaemonRunProcess(t, configPath, stateDir)
		waitDaemonRunStartedProxy(t, nextRun)
	}

	assertUplinkLease(t, uplink, owningRunLeaseAddress, owningRunLeaseRoute)
	assertAddressOnUplink(t, uplink, replacementLeaseAddress, false)
	assertRouteOnUplink(t, uplink, replacementLeaseRoute, false)
	readAppliedLeaseStateOfRun(t, readDaemonRunOwner(t).Token)
	stopDaemonRunProcess(t, nextRun)
}

type pausedDHCPHook struct {
	command           *exec.Cmd
	done              chan struct{}
	waitErr           error
	stderr            *bytes.Buffer
	configuration     []byte
	configurationFIFO string
	writer            *os.File
}

func (hook udhcpcHookInvocation) startPausedAfterItsOwnershipCheck(t *testing.T, token, action string, lease []string) *pausedDHCPHook {
	t.Helper()
	configuration, err := os.ReadFile(hook.configPath)
	if err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(t.TempDir(), "config.fifo")
	if err := unix.Mkfifo(fifo, uint32(filemode.PrivateFile)); err != nil {
		t.Fatal(err)
	}
	if fifo, err = filepath.EvalSymlinks(fifo); err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(t.Context(), hook.hookPath, action)
	command.Env = hook.environment(fifo, token, lease)
	paused := &pausedDHCPHook{command: command, done: make(chan struct{}), stderr: new(bytes.Buffer), configuration: configuration, configurationFIFO: fifo}
	command.Stderr = paused.stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		paused.waitErr = command.Wait()
		close(paused.done)
	}()
	t.Cleanup(func() {
		if paused.writer != nil {
			_ = paused.writer.Close()
		}
		_ = command.Process.Kill()
		<-paused.done
	})
	paused.serveAnEmptyConfigurationToTheTelemetryRead(t)
	paused.writer = paused.openWriterWhenTheHookOpensTheConfiguration(t)

	return paused
}

func (paused *pausedDHCPHook) serveAnEmptyConfigurationToTheTelemetryRead(t *testing.T) {
	t.Helper()
	writer := paused.openWriterWhenTheHookOpensTheConfiguration(t)
	paused.waitUntilTheHookHoldsTheConfigurationOpen(t, true)
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	paused.waitUntilTheHookHoldsTheConfigurationOpen(t, false)
}

func (paused *pausedDHCPHook) openWriterWhenTheHookOpensTheConfiguration(t *testing.T) *os.File {
	t.Helper()
	var writer *os.File
	paused.waitUntil(t, "open the configuration", func() bool {
		fd, err := unix.Open(paused.configurationFIFO, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENXIO) {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		writer = os.NewFile(uintptr(fd), paused.configurationFIFO)

		return true
	})

	return writer
}

func (paused *pausedDHCPHook) waitUntilTheHookHoldsTheConfigurationOpen(t *testing.T, held bool) {
	t.Helper()
	paused.waitUntil(t, fmt.Sprintf("hold the configuration open: %t", held), func() bool {
		return processHoldsFileOpen(t, paused.command.Process.Pid, paused.configurationFIFO) == held
	})
}

func (paused *pausedDHCPHook) waitUntil(t *testing.T, step string, reached func() bool) {
	t.Helper()
	deadline := time.Now().Add(daemonProcessWaitTimeout)
	for time.Now().Before(deadline) {
		select {
		case <-paused.done:
			t.Fatalf("DHCP hook ended before it reached the step %q: %v\n%s", step, paused.waitErr, paused.stderr)
		default:
		}
		if reached() {
			return
		}
		time.Sleep(processStatePoll)
	}
	t.Fatalf("DHCP hook did not reach the step %q", step)
}

func (paused *pausedDHCPHook) resumeAndWaitEnded(t *testing.T) {
	t.Helper()
	_, writeErr := paused.writer.Write(paused.configuration)
	closeErr := paused.writer.Close()
	paused.writer = nil
	if err := errors.Join(writeErr, closeErr); err != nil {
		t.Fatal(err)
	}
	select {
	case <-paused.done:
	case <-time.After(daemonProcessWaitTimeout):
		t.Fatal("DHCP hook did not end after it read the configuration")
	}
	if paused.waitErr != nil {
		t.Fatalf("DHCP hook: %v\n%s", paused.waitErr, paused.stderr)
	}
}

func processHoldsFileOpen(t *testing.T, pid int, path string) bool {
	t.Helper()
	descriptors := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(descriptors)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if target, err := os.Readlink(filepath.Join(descriptors, entry.Name())); err == nil && target == path {
			return true
		}
	}

	return false
}

func waitDaemonRunEndedOrWaitingForAFileLock(t *testing.T, process *daemonRunProcess) bool {
	t.Helper()
	deadline := time.Now().Add(daemonProcessWaitTimeout)
	for time.Now().Before(deadline) {
		select {
		case <-process.done:
			return true
		default:
		}
		if processWaitsForAFileLock(t, process.command.Process.Pid) {
			return false
		}
		time.Sleep(processStatePoll)
	}
	t.Fatal("daemon neither ended nor waited for a file lock")

	return false
}

func processWaitsForAFileLock(t *testing.T, pid int) bool {
	t.Helper()
	locks, err := os.ReadFile("/proc/locks")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(locks)) {
		fields := strings.Fields(line)
		if len(fields) > procLocksPIDField && fields[1] == "->" && fields[2] == "FLOCK" && fields[procLocksPIDField] == strconv.Itoa(pid) {
			return true
		}
	}

	return false
}

func replacementLeaseVariables() []string {
	return []string{"interface=" + stalenessTestUplinkName, "ip=192.0.2.61", "mask=24", "staticroutes=" + replacementLeaseRoute + " 192.0.2.1"}
}

func assertDelayedHooksOfTheEarlierRunChangeNothing(t *testing.T, uplink netlink.Link, hook udhcpcHookInvocation, earlierToken string, owningLease service.LeaseState) {
	t.Helper()
	for _, delayed := range []struct {
		action string
		lease  []string
	}{
		{action: "deconfig", lease: []string{"interface=" + stalenessTestUplinkName}},
		{action: "bound", lease: replacementLeaseVariables()},
		{action: "renew", lease: replacementLeaseVariables()},
	} {
		stderr := hook.deliver(t, earlierToken, delayed.action, delayed.lease)
		assertUplinkLease(t, uplink, owningRunLeaseAddress, owningRunLeaseRoute)
		assertAddressOnUplink(t, uplink, replacementLeaseAddress, false)
		assertRouteOnUplink(t, uplink, replacementLeaseRoute, false)
		if after, err := service.ReadLeaseState(); err != nil || !reflect.DeepEqual(after, owningLease) {
			t.Fatalf("lease state after the delayed %s: %+v (%v), want %+v", delayed.action, after, err, owningLease)
		}
		want := "ignored DHCP " + delayed.action + " from a client outside the daemon run that owns the IPTV network"
		if !strings.Contains(stderr, want) {
			t.Fatalf("delayed %s of the earlier run wrote %q, want %q", delayed.action, stderr, want)
		}
	}
}

func assertHooksOfTheOwningRunStillApply(t *testing.T, uplink netlink.Link, hook udhcpcHookInvocation, owningToken string) {
	t.Helper()
	hook.deliver(t, owningToken, "renew", replacementLeaseVariables())
	assertUplinkLease(t, uplink, replacementLeaseAddress, replacementLeaseRoute)
	assertAddressOnUplink(t, uplink, owningRunLeaseAddress, false)
	assertRouteOnUplink(t, uplink, owningRunLeaseRoute, false)
	if renewed := readAppliedLeaseStateOfRun(t, owningToken); renewed.Lease.Address != "192.0.2.61" {
		t.Fatalf("lease state after the owning run's renew: %+v", renewed)
	}

	hook.deliver(t, owningToken, "deconfig", []string{"interface=" + stalenessTestUplinkName})
	assertAddressOnUplink(t, uplink, replacementLeaseAddress, false)
	assertRouteOnUplink(t, uplink, replacementLeaseRoute, false)
	if _, err := service.ReadLeaseState(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lease state after the owning run's deconfig: %v", err)
	}
}

func readAppliedLeaseStateOfRun(t *testing.T, token string) service.LeaseState {
	t.Helper()
	state, err := service.ReadLeaseState()
	if err != nil {
		t.Fatal(err)
	}
	if state.Owner != token || !state.Applied {
		t.Fatalf("lease state %+v, want one applied for the run with token %q", state, token)
	}

	return state
}

type udhcpcHookInvocation struct {
	hookPath   string
	configPath string
	stateDir   string
}

func (hook udhcpcHookInvocation) environment(configPath, token string, lease []string) []string {
	return append([]string{
		"PATH=" + os.Getenv("PATH"), "UDM_IPTV_CONFIG=" + configPath, "UDM_IPTV_STATE_DIR=" + hook.stateDir,
		service.OwnerEnvironment + "=" + token,
	}, lease...)
}

func (hook udhcpcHookInvocation) deliver(t *testing.T, token, action string, lease []string) string {
	t.Helper()
	command := exec.CommandContext(t.Context(), hook.hookPath, action)
	command.Env = hook.environment(hook.configPath, token, lease)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		t.Fatalf("DHCP hook %s: %v\n%s", action, err, stderr.String())
	}

	return stderr.String()
}

func writeDHCPDaemonFixtureWithTheRealHook(t *testing.T) (string, string) {
	t.Helper()
	stateDir := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	hook := fmt.Sprintf("#!/bin/sh\nexec '%s' -test.run='^TestDHCPHookHelperProcess$' -- %s \"$1\"\n", executable, dhcpHookHelperProcessMarker)
	udhcpc := "#!/bin/sh\n" +
		"while [ \"$#\" -gt 0 ]\ndo\n\tif [ \"$1\" = -s ]\n\tthen\n\t\thook=$2\n\tfi\n\tshift\ndone\n" +
		"interface=" + stalenessTestUplinkName + " ip=192.0.2.60 mask=24 staticroutes='" + owningRunLeaseRoute + " 192.0.2.1' \"$hook\" bound\n" +
		"exec sleep 60\n"
	standIns := filepath.Join(stateDir, "stand-ins")
	for path, script := range map[string]string{
		filepath.Join(stateDir, "bin", "udhcpc-hook"):  hook,
		filepath.Join(standIns, "udhcpc"):              udhcpc,
		filepath.Join(standIns, config.ProxyImproxy):   "#!/bin/sh\nexec sleep 60\n",
		filepath.Join(standIns, config.ProxyIgmpproxy): "#!/bin/sh\nexec sleep 60\n",
		filepath.Join(standIns, "iptables"):            "#!/bin/sh\n[ \"$1\" = --version ] && echo 'iptables v1.8.10'\nexit 0\n",
	} {
		if err := atomicfile.Write(path, []byte(script), filemode.PrivateExecutable); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", standIns+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NOTIFY_SOCKET", "")
	value := config.DefaultKPN()
	value.WAN.Interface = stalenessTestUplinkName
	value.WAN.VLAN = 0
	value.WAN.NATDestinations = nil
	value.LAN.Interfaces = []string{"lo"}
	value.Telemetry = config.Telemetry{}
	configPath := filepath.Join(stateDir, "config.json")
	if err := config.Save(configPath, value); err != nil {
		t.Fatal(err)
	}

	return configPath, stateDir
}

func enterPrivateNetworkAndRuntimeNamespaces(t *testing.T) {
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

func addVethUplinkWithCarrier(t *testing.T, name string) netlink.Link {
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

func startDaemonRunProcess(t *testing.T, configPath, stateDir string) *daemonRunProcess {
	t.Helper()
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDaemonRunHelperProcess$", "--", daemonRunHelperProcessMarker)
	command.Env = append(os.Environ(), "UDM_IPTV_CONFIG="+configPath, "UDM_IPTV_STATE_DIR="+stateDir)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	process := &daemonRunProcess{command: command, done: make(chan struct{}), output: new(bytes.Buffer)}
	command.Stdout, command.Stderr = process.output, process.output
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		process.waitErr = command.Wait()
		close(process.done)
	}()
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

func waitDaemonRunStartedProxy(t *testing.T, process *daemonRunProcess) {
	t.Helper()
	deadline := time.Now().Add(daemonProcessWaitTimeout)
	for time.Now().Before(deadline) {
		if _, err := service.ReadRuntimeState(); err == nil {
			return
		}
		select {
		case <-process.done:
			t.Fatalf("daemon ended before starting the proxy: %v\n%s", process.waitErr, process.output)
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatalf("daemon did not start the proxy\n%s", process.output)
}

func stopDaemonRunProcess(t *testing.T, process *daemonRunProcess) {
	t.Helper()
	signalDaemonRunToStop(t, process)
	waitDaemonRunEnded(t, process)
}

func signalDaemonRunToStop(t *testing.T, process *daemonRunProcess) {
	t.Helper()
	if err := process.command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
}

func waitDaemonRunEnded(t *testing.T, process *daemonRunProcess) {
	t.Helper()
	select {
	case <-process.done:
	case <-time.After(daemonProcessWaitTimeout):
		t.Fatalf("daemon did not end\n%s", process.output)
	}
	if process.waitErr != nil {
		t.Fatalf("stopped daemon: %v\n%s", process.waitErr, process.output)
	}
}

func readDaemonRunOwner(t *testing.T) service.Owner {
	t.Helper()
	owner, err := service.ReadOwner()
	if err != nil {
		t.Fatal(err)
	}

	return owner
}

func assertUplinkLease(t *testing.T, uplink netlink.Link, address, route string) {
	t.Helper()
	assertAddressOnUplink(t, uplink, address, true)
	assertRouteOnUplink(t, uplink, route, true)
}

func assertAddressOnUplink(t *testing.T, uplink netlink.Link, value string, want bool) {
	t.Helper()
	addresses, err := netlink.AddrList(uplink, netlink.FAMILY_V4)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, address := range addresses {
		found = found || address.IPNet.String() == value
	}
	if found != want {
		t.Fatalf("%s on %s: %t, want %t (%v)", value, uplink.Attrs().Name, found, want, addresses)
	}
}

func assertRouteOnUplink(t *testing.T, uplink netlink.Link, destination string, want bool) {
	t.Helper()
	_, prefix, err := net.ParseCIDR(destination)
	if err != nil {
		t.Fatal(err)
	}
	routes, err := netlink.RouteList(uplink, netlink.FAMILY_V4)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, route := range routes {
		found = found || (route.Dst != nil && route.Dst.String() == prefix.String())
	}
	if found != want {
		t.Fatalf("route %s on %s: %t, want %t (%v)", destination, uplink.Attrs().Name, found, want, routes)
	}
}
