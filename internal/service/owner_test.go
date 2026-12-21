package service

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

func TestDaemonLockRefusesASecondRun(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "run")
	release, err := lockDaemon(dir)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != filemode.PrivateDir {
		t.Fatalf("runtime directory mode = %o, want %o", info.Mode().Perm(), filemode.PrivateDir)
	}
	if _, err := lockDaemon(dir); !errors.Is(err, errDaemonRunning) {
		t.Fatalf("second run: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	release, err = lockDaemon(dir)
	if err != nil {
		t.Fatalf("run after release: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonLockNamesTheHolder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	release, err := lockDaemon(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	}()
	owner, err := newOwner("iptv", &netlink.Dummy{Index: 7})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeOwner(dir, owner); err != nil {
		t.Fatal(err)
	}
	_, err = lockDaemon(dir)
	if !errors.Is(err, errDaemonRunning) || !strings.Contains(err.Error(), "PID "+strconv.Itoa(os.Getpid())) {
		t.Fatalf("holder not named: %v", err)
	}
}

func TestRunTokensAreDistinct(t *testing.T) {
	t.Parallel()
	first, err := newOwner("iptv", &netlink.Dummy{Index: 7})
	if err != nil {
		t.Fatal(err)
	}
	second, err := newOwner("iptv", &netlink.Dummy{Index: 8})
	if err != nil {
		t.Fatal(err)
	}
	if first.Token == second.Token || first.Token == "" {
		t.Fatalf("run tokens are not distinct: %q %q", first.Token, second.Token)
	}
}

func TestOwnerRecordRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	owner, err := newOwner("iptv", &netlink.Dummy{Index: 7})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeOwner(dir, owner); err != nil {
		t.Fatal(err)
	}
	read, err := readOwner(dir)
	if err != nil {
		t.Fatal(err)
	}
	if read.Token != owner.Token || read.PID != os.Getpid() || read.Interface != "iptv" || read.LinkIndex != 7 || read.StartedAt.IsZero() {
		t.Fatalf("owner record = %+v", read)
	}
}

var errAppliedLeaseFailed = errors.New("apply the lease")

func TestHookAppliesOnlyForTheRunHoldingTheOwnerFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	owner, err := newOwner("iptv", &netlink.Dummy{Index: 7})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeOwner(dir, owner); err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		token   string
		allowed bool
		err     error
	}{
		"owning run":  {owner.Token, true, errAppliedLeaseFailed},
		"earlier run": {"run-a", false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			applied := false
			allowed, err := applyWhileHookOwnsNetwork(dir, test.token, func() error {
				applied = true

				return errAppliedLeaseFailed
			})
			if allowed != test.allowed || applied != test.allowed || !errors.Is(err, test.err) {
				t.Fatalf("allowed=%v applied=%v err=%v", allowed, applied, err)
			}
		})
	}
}

func TestHookWithoutAnOwnerLockFileChecksOnlyTheOwnerFile(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		token   string
		allowed bool
	}{
		"untagged client": {"", true},
		"tagged client":   {"run-a", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			applied := false
			allowed, err := applyWhileHookOwnsNetwork(t.TempDir(), test.token, func() error {
				applied = true

				return nil
			})
			if err != nil || allowed != test.allowed || applied != test.allowed {
				t.Fatalf("allowed=%v applied=%v err=%v", allowed, applied, err)
			}
		})
	}
}

func TestHookFailsWhenItCannotIdentifyTheOwningRun(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(t *testing.T, dir string){
		"unreadable owner file": func(t *testing.T, dir string) {
			t.Helper()
			if err := atomicfile.Write(filepath.Join(dir, ownerLockFile), nil, filemode.PrivateFile); err != nil {
				t.Fatal(err)
			}
			if err := atomicfile.Write(filepath.Join(dir, ownerFile), []byte("{"), filemode.SharedFile); err != nil {
				t.Fatal(err)
			}
		},
		"owner lock file behind a symlink": func(t *testing.T, dir string) {
			t.Helper()
			if err := os.Symlink(filepath.Join(dir, "elsewhere"), filepath.Join(dir, ownerLockFile)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			prepare(t, dir)
			applied := false
			allowed, err := applyWhileHookOwnsNetwork(dir, "run-a", func() error {
				applied = true

				return nil
			})
			if allowed || applied || err == nil || !strings.Contains(err.Error(), "identify the owner of the IPTV network") {
				t.Fatalf("allowed=%v applied=%v err=%v", allowed, applied, err)
			}
		})
	}
}

func TestOwnerFileChangesWaitForTheHookActingOnTheOwner(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change func(dir string, next Owner) error
		after  func(t *testing.T, dir string, next Owner)
	}{
		"write": {
			change: writeOwner,
			after: func(t *testing.T, dir string, next Owner) {
				t.Helper()
				if read, err := readOwner(dir); err != nil || read.Token != next.Token {
					t.Fatalf("owner after the hook = %+v (%v), want token %q", read, err, next.Token)
				}
			},
		},
		"remove": {
			change: func(dir string, _ Owner) error { return removeOwner(dir) },
			after: func(t *testing.T, dir string, _ Owner) {
				t.Helper()
				if _, err := readOwner(dir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("owner after the hook: %v", err)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			next := ownerWithIndex(t, 8)
			changeOwnerFileWhileTheOwningHookApplies(t, dir, func() error { return test.change(dir, next) })
			test.after(t, dir, next)
		})
	}
}

func changeOwnerFileWhileTheOwningHookApplies(t *testing.T, dir string, change func() error) {
	t.Helper()
	owning := ownerWithIndex(t, 7)
	if err := writeOwner(dir, owning); err != nil {
		t.Fatal(err)
	}
	changed := make(chan error, 1)
	allowed, err := applyWhileHookOwnsNetwork(dir, owning.Token, func() error {
		go func() { changed <- change() }()
		waitForBlockedOwnerLock(t, dir)
		if read, err := readOwner(dir); err != nil || read.Token != owning.Token {
			t.Fatalf("owner while the hook applies = %+v (%v), want token %q", read, err, owning.Token)
		}

		return nil
	})
	if !allowed || err != nil {
		t.Fatalf("allowed=%v err=%v", allowed, err)
	}
	if err := <-changed; err != nil {
		t.Fatal(err)
	}
}

func TestOwnerFileChangesFailWithoutTheRuntimeDirectory(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "missing")
	if err := writeOwner(dir, ownerWithIndex(t, 7)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("write without the runtime directory: %v", err)
	}
	if err := removeOwner(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("remove without the runtime directory: %v", err)
	}
}

func TestOwnerFileWriteFailureReleasesTheOwnerLock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ownerFile), filemode.PrivateDir); err != nil {
		t.Fatal(err)
	}
	if err := writeOwner(dir, ownerWithIndex(t, 7)); err == nil {
		t.Fatal("wrote the owner file over a directory")
	}
	unlock, err := lockOwnerFile(dir, 0, unix.LOCK_EX|unix.LOCK_NB)
	if err != nil {
		t.Fatalf("owner lock after the failed write: %v", err)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
}

func TestOwnerLockReleaseFreesTheLockWhileAForkedChildStillSharesTheDescriptor(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	unlock, err := lockOwnerFileExclusively(dir)
	if err != nil {
		t.Fatal(err)
	}
	forkedChildDescriptorCopy := duplicateHeldOwnerLockDescriptor(t, dir)
	defer func() {
		if err := forkedChildDescriptorCopy.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	relock, err := lockOwnerFile(dir, 0, unix.LOCK_EX|unix.LOCK_NB)
	if err != nil {
		t.Fatalf("owner lock after release while a forked child shares the descriptor: %v", err)
	}
	if err := relock(); err != nil {
		t.Fatal(err)
	}
}

// A child between fork and execve shares the parent's open file descriptions, and flock locks belong to those.
func duplicateHeldOwnerLockDescriptor(t *testing.T, dir string) *os.File {
	t.Helper()
	path := filepath.Join(dir, ownerLockFile)
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if err != nil || target != path {
			continue
		}
		fd, err := strconv.Atoi(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		duplicate, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}

		return os.NewFile(uintptr(duplicate), path)
	}
	t.Fatalf("no open descriptor for %s", path)

	return nil
}

func ownerWithIndex(t *testing.T, index int) Owner {
	t.Helper()
	owner, err := newOwner("iptv", &netlink.Dummy{Index: index})
	if err != nil {
		t.Fatal(err)
	}

	return owner
}

const procLocksDeviceAndInodeField = 6

func waitForBlockedOwnerLock(t *testing.T, dir string) {
	t.Helper()
	info, err := os.Stat(filepath.Join(dir, ownerLockFile))
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("stat of the owner lock file: %T", info.Sys())
	}
	inode := ":" + strconv.FormatUint(stat.Ino, 10)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		locks, err := os.ReadFile("/proc/locks")
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(locks)) {
			fields := strings.Fields(line)
			if len(fields) > procLocksDeviceAndInodeField && fields[1] == "->" && strings.HasSuffix(fields[procLocksDeviceAndInodeField], inode) {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no owner file change waited for the owner lock")
}

func TestHookOwnership(t *testing.T) {
	t.Parallel()
	held := Owner{Token: "run-b"}
	for name, test := range map[string]struct {
		owner   Owner
		readErr error
		token   string
		allowed bool
		err     error
	}{
		"own client":                 {held, nil, "run-b", true, nil},
		"previous run's client":      {held, nil, "run-a", false, nil},
		"untagged client while held": {held, nil, "", false, nil},
		"own client, record gone":    {Owner{}, os.ErrNotExist, "run-b", false, nil},
		"untagged client, no owner":  {Owner{}, os.ErrNotExist, "", true, nil},
		"unreadable record":          {Owner{}, os.ErrPermission, "run-b", false, os.ErrPermission},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			allowed, err := hookAllowed(test.owner, test.readErr, test.token)
			if allowed != test.allowed || !errors.Is(err, test.err) {
				t.Fatalf("allowed=%v err=%v", allowed, err)
			}
		})
	}
}
