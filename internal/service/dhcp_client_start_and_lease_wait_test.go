package service

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/filemode"
	"github.com/kjanat/udm-iptv/internal/network"
)

const (
	leaseWaitTestTarget = "iptv-test"
	leaseWaitTestOwner  = "owning-run"
)

func shortDHCPLeaseWaitScheduleInTemporaryDirectory(t *testing.T) dhcpLeaseWaitSchedule {
	t.Helper()

	return dhcpLeaseWaitSchedule{
		leaseStatePath: filepath.Join(t.TempDir(), "lease.json"),
		acquireTimeout: 200 * time.Millisecond,
		pollInterval:   5 * time.Millisecond,
	}
}

func runningDHCPClientStandIn() *managedProcess {
	return &managedProcess{done: make(chan struct{})}
}

func writeLeaseStateFile(t *testing.T, path string, state LeaseState) {
	t.Helper()
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicfile.Write(path, data, filemode.SharedFile); err != nil {
		t.Fatal(err)
	}
}

func writeLeaseStateFileAfterSomePolls(t *testing.T, schedule dhcpLeaseWaitSchedule, state LeaseState) <-chan error {
	t.Helper()
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	written := make(chan error, 1)
	go func() {
		time.Sleep(10 * schedule.pollInterval)
		written <- atomicfile.Write(schedule.leaseStatePath, data, filemode.SharedFile)
	}()

	return written
}

func appliedLeaseStateForOwner(owner string) LeaseState {
	return LeaseState{Owner: owner, Applied: true, Lease: network.Lease{Action: "bound", Interface: leaseWaitTestTarget}}
}

func TestDHCPLeaseWaitPollsPastAMissingLeaseStateUntilTheHookWritesIt(t *testing.T) {
	schedule := shortDHCPLeaseWaitScheduleInTemporaryDirectory(t)
	schedule.acquireTimeout = 5 * time.Second
	written := writeLeaseStateFileAfterSomePolls(t, schedule, appliedLeaseStateForOwner(leaseWaitTestOwner))
	err := waitDHCPLease(t.Context(), runningDHCPClientStandIn(), schedule, leaseWaitTestTarget, leaseWaitTestOwner)
	if writeErr := <-written; writeErr != nil {
		t.Fatal(writeErr)
	}
	if err != nil {
		t.Fatalf("wait after the hook wrote the lease: %v", err)
	}
}

func TestDHCPLeaseWaitTimeoutWithoutALeaseStateCarriesNoReadFailure(t *testing.T) {
	schedule := shortDHCPLeaseWaitScheduleInTemporaryDirectory(t)
	err := waitDHCPLease(t.Context(), runningDHCPClientStandIn(), schedule, leaseWaitTestTarget, leaseWaitTestOwner)
	if !errors.Is(err, errDHCPLeaseTimeout) || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("timeout without a lease state: %v", err)
	}
}

func TestDHCPLeaseWaitTimeoutCarriesAPersistentLeaseStateParseFailure(t *testing.T) {
	schedule := shortDHCPLeaseWaitScheduleInTemporaryDirectory(t)
	if err := atomicfile.Write(schedule.leaseStatePath, []byte("{truncated"), filemode.SharedFile); err != nil {
		t.Fatal(err)
	}
	err := waitDHCPLease(t.Context(), runningDHCPClientStandIn(), schedule, leaseWaitTestTarget, leaseWaitTestOwner)
	var syntax *json.SyntaxError
	if !errors.Is(err, errDHCPLeaseTimeout) || !errors.As(err, &syntax) || !strings.Contains(err.Error(), schedule.leaseStatePath) {
		t.Fatalf("timeout after a persistent parse failure: %v", err)
	}
}

func TestDHCPLeaseWaitTimeoutCarriesAnUnreadableLeaseStateFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file without read permission")
	}
	schedule := shortDHCPLeaseWaitScheduleInTemporaryDirectory(t)
	writeLeaseStateFile(t, schedule.leaseStatePath, appliedLeaseStateForOwner(leaseWaitTestOwner))
	if err := os.Chmod(schedule.leaseStatePath, 0); err != nil {
		t.Fatal(err)
	}
	err := waitDHCPLease(t.Context(), runningDHCPClientStandIn(), schedule, leaseWaitTestTarget, leaseWaitTestOwner)
	if !errors.Is(err, errDHCPLeaseTimeout) || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("timeout after an unreadable lease state: %v", err)
	}
}

func TestDHCPLeaseWaitTimeoutDropsAParseFailureOnceTheHookReplacesTheLeaseState(t *testing.T) {
	schedule := shortDHCPLeaseWaitScheduleInTemporaryDirectory(t)
	if err := atomicfile.Write(schedule.leaseStatePath, []byte("{truncated"), filemode.SharedFile); err != nil {
		t.Fatal(err)
	}
	replaced := writeLeaseStateFileAfterSomePolls(t, schedule, appliedLeaseStateForOwner("earlier-run"))
	err := waitDHCPLease(t.Context(), runningDHCPClientStandIn(), schedule, leaseWaitTestTarget, leaseWaitTestOwner)
	if writeErr := <-replaced; writeErr != nil {
		t.Fatal(writeErr)
	}
	var syntax *json.SyntaxError
	if !errors.Is(err, errDHCPLeaseTimeout) || errors.As(err, &syntax) {
		t.Fatalf("timeout after the hook replaced a corrupt lease state: %v", err)
	}
}

type dhcpClientStandInInStateDirectory struct {
	daemon           *Daemon
	hookPath         string
	clientRanMarker  string
	configuredValues config.Config
}

func prepareDHCPClientStandInInStateDirectory(t *testing.T) dhcpClientStandInInStateDirectory {
	t.Helper()
	stateDir := t.TempDir()
	standIns := filepath.Join(stateDir, "stand-ins")
	clientRanMarker := filepath.Join(stateDir, "udhcpc-ran")
	if err := atomicfile.Write(filepath.Join(standIns, "udhcpc"), []byte("#!/bin/sh\n: > '"+clientRanMarker+"'\nexit 0\n"), filemode.PrivateExecutable); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", standIns+string(os.PathListSeparator)+os.Getenv("PATH"))

	return dhcpClientStandInInStateDirectory{
		daemon:           &Daemon{StateDir: stateDir, Out: io.Discard, Err: io.Discard},
		hookPath:         filepath.Join(stateDir, "bin", "udhcpc-hook"),
		clientRanMarker:  clientRanMarker,
		configuredValues: config.DefaultKPN(),
	}
}

func (fixture dhcpClientStandInInStateDirectory) assertClientRan(t *testing.T, want bool) {
	t.Helper()
	_, err := os.Stat(fixture.clientRanMarker)
	if ran := err == nil; ran != want {
		t.Fatalf("udhcpc ran: %t, want %t", ran, want)
	}
}

func TestDHCPClientRefusesToStartWithoutTheHook(t *testing.T) {
	fixture := prepareDHCPClientStandInInStateDirectory(t)
	process, err := fixture.daemon.startDHCPClient(t.Context(), fixture.configuredValues, leaseWaitTestOwner)
	if process != nil || !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), fixture.hookPath) {
		t.Fatalf("start without the hook: %v", err)
	}
	fixture.assertClientRan(t, false)
}

func TestDHCPClientRefusesToStartWithANonExecutableHook(t *testing.T) {
	fixture := prepareDHCPClientStandInInStateDirectory(t)
	if err := atomicfile.Write(fixture.hookPath, []byte("#!/bin/sh\nexit 0\n"), filemode.SharedFile); err != nil {
		t.Fatal(err)
	}
	process, err := fixture.daemon.startDHCPClient(t.Context(), fixture.configuredValues, leaseWaitTestOwner)
	if process != nil || !errors.Is(err, errDHCPHookNotExecutable) || !strings.Contains(err.Error(), fixture.hookPath) {
		t.Fatalf("start with a non-executable hook: %v", err)
	}
	fixture.assertClientRan(t, false)
}

func TestDHCPClientRefusesToStartWithADirectoryAsTheHook(t *testing.T) {
	fixture := prepareDHCPClientStandInInStateDirectory(t)
	if err := os.MkdirAll(fixture.hookPath, filemode.PrivateExecutable); err != nil {
		t.Fatal(err)
	}
	process, err := fixture.daemon.startDHCPClient(t.Context(), fixture.configuredValues, leaseWaitTestOwner)
	if process != nil || !errors.Is(err, errDHCPHookNotExecutable) || !strings.Contains(err.Error(), fixture.hookPath) {
		t.Fatalf("start with a directory as the hook: %v", err)
	}
	fixture.assertClientRan(t, false)
}

func TestDHCPClientStartsWithAnExecutableHook(t *testing.T) {
	fixture := prepareDHCPClientStandInInStateDirectory(t)
	if err := atomicfile.Write(fixture.hookPath, []byte("#!/bin/sh\nexit 0\n"), filemode.PrivateExecutable); err != nil {
		t.Fatal(err)
	}
	process, err := fixture.daemon.startDHCPClient(t.Context(), fixture.configuredValues, leaseWaitTestOwner)
	if process != nil || !errors.Is(err, errProcessExited) {
		t.Fatalf("start with an executable hook and a client that exits: %v", err)
	}
	fixture.assertClientRan(t, true)
}
