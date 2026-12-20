//go:build linux && integration

package service

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	systemd "github.com/coreos/go-systemd/v22/dbus"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/filemode"
	"github.com/kjanat/udm-iptv/internal/network"
)

const (
	multicastProxyStandInMarker            = "process-multicast-proxy-stand-in"
	systemdServiceNetworkPreparationMarker = "process-systemd-service-network-preparation"
	systemdDaemonServiceLeaseAddress       = "192.0.2.60/24"
	systemdDaemonServicePollInterval       = 50 * time.Millisecond
	systemdServiceEndReportMarker          = "process-systemd-service-end-report"
	systemdServiceEnded                    = "SYSTEMD_SERVICE_END "
	systemdServiceSuccess                  = "success exited 0"
	systemdServiceFailure                  = "exit-code exited 1"
	daemonRunWithoutAnError                = "<nil>"
)

// Linux include/uapi/linux/mroute.h defines MRT_INIT, MRT_ADD_VIF and the struct vifctl layout.
const (
	multicastRoutingInit                = 200
	multicastRoutingAddVirtualInterface = 202
	virtualInterfaceControlSize         = 16
	virtualInterfaceThresholdOffset     = 3
	virtualInterfaceLocalAddressOffset  = 8
)

func TestMulticastProxyStandInHelper(t *testing.T) {
	if os.Args[len(os.Args)-1] != multicastProxyStandInMarker {
		return
	}
	value, err := config.Load(os.Getenv("UDM_IPTV_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	exit := make(chan os.Signal, 1)
	signal.Notify(exit, syscall.SIGUSR1)
	registerMulticastVirtualInterfaces(t, append([]string{network.Target(value)}, value.LAN.Interfaces...))
	<-exit
	os.Exit(0)
}

func registerMulticastVirtualInterfaces(t *testing.T, names []string) {
	t.Helper()
	socket, err := unix.Socket(unix.AF_INET, unix.SOCK_RAW, unix.IPPROTO_IGMP)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.SetsockoptInt(socket, unix.IPPROTO_IP, multicastRoutingInit, 1); err != nil {
		t.Fatal(err)
	}
	var index uint16
	for _, name := range names {
		control := make([]byte, virtualInterfaceControlSize)
		binary.NativeEndian.PutUint16(control, index)
		control[virtualInterfaceThresholdOffset] = 1
		copy(control[virtualInterfaceLocalAddressOffset:], interfaceIPv4Address(t, name))
		if err := unix.SetsockoptString(socket, unix.IPPROTO_IP, multicastRoutingAddVirtualInterface, string(control)); err != nil {
			t.Fatalf("register %s as multicast interface %d: %v", name, index, err)
		}
		index++
	}
}

func interfaceIPv4Address(t *testing.T, name string) net.IP {
	t.Helper()
	link, err := net.InterfaceByName(name)
	if err != nil {
		t.Fatal(err)
	}
	addresses, err := link.Addrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range addresses {
		if prefix, ok := address.(*net.IPNet); ok && prefix.IP.To4() != nil {
			return prefix.IP.To4()
		}
	}
	t.Fatalf("%s has no IPv4 address", name)

	return nil
}

func TestSystemdServiceNetworkPreparationHelper(t *testing.T) {
	if os.Args[len(os.Args)-1] != systemdServiceNetworkPreparationMarker {
		return
	}
	loopback, err := netlink.LinkByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(loopback); err != nil {
		t.Fatal(err)
	}
	if _, err := netlink.LinkByName("wan-test"); err != nil {
		addUpLink(t, "wan-test")
	}
	os.Exit(0)
}

func TestSystemdServiceEndReportHelper(_ *testing.T) {
	if os.Args[len(os.Args)-1] != systemdServiceEndReportMarker {
		return
	}
	_, _ = fmt.Fprintf(os.Stdout, "%s%s %s %s\n", systemdServiceEnded, os.Getenv("SERVICE_RESULT"), os.Getenv("EXIT_CODE"), os.Getenv("EXIT_STATUS"))
	os.Exit(0)
}

type systemdDaemonService struct {
	connection *systemd.Conn
	unit       string
	runtimeDir string
	log        string
}

func requireSystemdAsPID1AndRoot(t *testing.T) {
	t.Helper()
	comm, err := os.ReadFile("/proc/1/comm")
	if err != nil || strings.TrimSpace(string(comm)) != "systemd" {
		t.Skipf("systemd is not PID 1 (%q, %v)", comm, err)
	}
	if os.Geteuid() != 0 {
		t.Skip("the systemd system manager runs the daemon test unit for root only")
	}
}

func installSystemdDaemonService(t *testing.T) (context.Context, systemdDaemonService) {
	t.Helper()
	requireSystemdAsPID1AndRoot(t)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
	t.Cleanup(cancel)
	connection, err := systemd.NewSystemConnectionContext(context.WithoutCancel(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(connection.Close)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	configPath, stateDir := dhcpDaemonFixture(t, systemdDaemonServiceLeaseAddress)
	proxy := fmt.Sprintf("#!/bin/sh\nexec '%s' '-test.run=^TestMulticastProxyStandInHelper$' -- %s\n", executable, multicastProxyStandInMarker)
	if err := atomicfile.Write(filepath.Join(stateDir, "stand-ins", config.ProxyImproxy), []byte(proxy), filemode.PrivateExecutable); err != nil {
		t.Fatal(err)
	}
	service := systemdDaemonService{
		connection: connection,
		unit:       fmt.Sprintf("udm-iptv-%s-%d.service", strings.ReplaceAll(t.Name(), "/", "-"), os.Getpid()),
		runtimeDir: t.TempDir(),
		log:        filepath.Join(t.TempDir(), "daemon.log"),
	}
	path := filepath.Join(t.TempDir(), service.unit)
	if err := atomicfile.Write(path, []byte(service.unitFile(executable, configPath, stateDir)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.LinkUnitFilesContext(ctx, []string{path}, true, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { service.remove(t) })
	if err := connection.ReloadContext(ctx); err != nil {
		t.Fatal(err)
	}

	return ctx, service
}

func (service systemdDaemonService) unitFile(executable, configPath, stateDir string) string {
	return fmt.Sprintf(`[Unit]
Description=IPTV daemon stop classification test
[Service]
Type=notify
NotifyAccess=main
Environment="PATH=%s" "UDM_IPTV_CONFIG=%s" "UDM_IPTV_STATE_DIR=%s"
ExecStartPre="%s" "-test.run=^TestSystemdServiceNetworkPreparationHelper$$" -- %s
ExecStart="%s" "-test.run=^TestDaemonHelper$$" -- %s
ExecStopPost="%s" "-test.run=^TestSystemdServiceEndReportHelper$$" -- %s
TimeoutStartSec=45s
TimeoutStopSec=30s
KillMode=mixed
PrivateNetwork=yes
BindPaths=%s:%s
StandardOutput=append:%s
StandardError=append:%s
`, os.Getenv("PATH"), configPath, stateDir,
		executable, systemdServiceNetworkPreparationMarker,
		executable, daemonHelperMarker,
		executable, systemdServiceEndReportMarker,
		service.runtimeDir, runtimeDir, service.log, service.log)
}

func (service systemdDaemonService) remove(t *testing.T) {
	t.Helper()
	cleanup, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if err := runUnitJob(cleanup, service.connection, systemdStopUnitJob, service.unit); err != nil {
		t.Error(err)
	}
	if err := service.connection.ResetFailedUnitContext(cleanup, service.unit); err != nil && !NoSuchUnit(err) {
		t.Error(err)
	}
	if _, err := service.connection.DisableUnitFilesContext(cleanup, []string{service.unit}, true); err != nil {
		t.Error(err)
	}
	if err := service.connection.ReloadContext(cleanup); err != nil {
		t.Error(err)
	}
	if t.Failed() {
		data, err := os.ReadFile(service.log)
		t.Logf("daemon unit output (%v):\n%s", err, data)
	}
}

func (service systemdDaemonService) start(ctx context.Context, t *testing.T) {
	t.Helper()
	if err := runUnitJob(ctx, service.connection, systemdStartUnitJob, service.unit); err != nil {
		t.Fatalf("start the daemon unit: %v\n%s", err, service.output(t))
	}
}

func (service systemdDaemonService) mainPID(ctx context.Context, t *testing.T) uint32 {
	t.Helper()
	properties, err := service.connection.GetUnitTypePropertiesContext(ctx, service.unit, "Service")
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := properties["MainPID"].(uint32)

	return pid
}

func (service systemdDaemonService) proxyPID(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(service.runtimeDir, filepath.Base(runtimeStatePath)))
	if err != nil {
		t.Fatal(err)
	}
	var state RuntimeState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	if state.ProxyPID <= 0 {
		t.Fatalf("the daemon wrote no proxy PID to its state file: %+v", state)
	}

	return state.ProxyPID
}

func (service systemdDaemonService) waitForTheRunToEndAs(ctx context.Context, t *testing.T, want string) {
	t.Helper()
	ticker := time.NewTicker(systemdDaemonServicePollInterval)
	defer ticker.Stop()
	for {
		unit, err := service.connection.GetUnitPropertiesContext(ctx, service.unit)
		if err != nil {
			t.Fatal(err)
		}
		if state, _ := unit["ActiveState"].(string); state == "inactive" || state == "failed" {
			if state != want {
				t.Fatalf("the daemon unit ended %s, want %s\n%s", state, want, service.output(t))
			}

			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the daemon unit is still %v, want it to end %s\n%s", unit["ActiveState"], want, service.output(t))
		case <-ticker.C:
		}
	}
}

func (service systemdDaemonService) output(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(service.log)
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

func linesAfter(output, prefix string) []string {
	var found []string
	for line := range strings.Lines(output) {
		if rest, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), prefix); ok {
			found = append(found, rest)
		}
	}

	return found
}

func (service systemdDaemonService) requireRunsEndedAs(t *testing.T, systemdEnds, daemonReturns []string) {
	t.Helper()
	output := service.output(t)
	if got := linesAfter(output, systemdServiceEnded); !slices.Equal(got, systemdEnds) {
		t.Fatalf("systemd ended the daemon runs as %q, want %q\n%s", got, systemdEnds, output)
	}
	if got := linesAfter(output, daemonReturned); !slices.Equal(got, daemonReturns) {
		t.Fatalf("the daemon runs returned %q, want %q\n%s", got, daemonReturns, output)
	}
}

func (service systemdDaemonService) requireRunsEndedWithoutACrashClassification(t *testing.T, runs int) {
	t.Helper()
	service.requireRunsEndedAs(t, slices.Repeat([]string{systemdServiceSuccess}, runs), slices.Repeat([]string{daemonRunWithoutAnError}, runs))
	if output := service.output(t); strings.Contains(output, errProcessExited.Error()) {
		t.Fatalf("daemon output reports an unexpected exit\n%s", output)
	}
}

func TestSystemdStopEndsTheDaemonServiceWithoutACrashClassification(t *testing.T) {
	ctx, service := installSystemdDaemonService(t)
	service.start(ctx, t)
	if err := runUnitJob(ctx, service.connection, systemdStopUnitJob, service.unit); err != nil {
		t.Fatal(err)
	}
	service.requireRunsEndedWithoutACrashClassification(t, 1)
}

func TestSystemdRestartEndsThePreviousDaemonRunWithoutACrashClassification(t *testing.T) {
	ctx, service := installSystemdDaemonService(t)
	service.start(ctx, t)
	previous := service.mainPID(ctx, t)
	if err := runUnitJob(ctx, service.connection, systemdRestartUnitJob, service.unit); err != nil {
		t.Fatalf("restart the daemon unit: %v\n%s", err, service.output(t))
	}
	if next := service.mainPID(ctx, t); next == 0 || next == previous {
		t.Fatalf("restart left main PID %d, previous run %d", next, previous)
	}
	service.requireRunsEndedWithoutACrashClassification(t, 1)
	if err := runUnitJob(ctx, service.connection, systemdStopUnitJob, service.unit); err != nil {
		t.Fatal(err)
	}
	service.requireRunsEndedWithoutACrashClassification(t, 2)
}

func TestSystemdProxyExitWhileTheDaemonServiceRunsFailsTheUnit(t *testing.T) {
	for name, exit := range map[string]struct {
		signal syscall.Signal
		report string
	}{
		"SIGTERM":    {signal: syscall.SIGTERM, report: "improxy exited: signal: terminated"},
		"SIGKILL":    {signal: syscall.SIGKILL, report: "improxy exited: signal: killed"},
		"clean exit": {signal: syscall.SIGUSR1, report: errProxyExited.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, service := installSystemdDaemonService(t)
			service.start(ctx, t)
			if err := syscall.Kill(service.proxyPID(t), exit.signal); err != nil {
				t.Fatal(err)
			}
			service.waitForTheRunToEndAs(ctx, t, "failed")
			service.requireRunsEndedAs(t, []string{systemdServiceFailure}, []string{exit.report})
		})
	}
}

func TestSystemdSIGTERMToTheWholeControlGroupStopsTheDaemonServiceWithoutACrashClassification(t *testing.T) {
	ctx, service := installSystemdDaemonService(t)
	service.start(ctx, t)
	if err := service.connection.KillUnitWithTarget(ctx, service.unit, systemd.All, int32(syscall.SIGTERM)); err != nil {
		t.Fatal(err)
	}
	service.waitForTheRunToEndAs(ctx, t, "inactive")
	service.requireRunsEndedWithoutACrashClassification(t, 1)
}
