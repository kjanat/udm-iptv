package proxycheck

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/godbus/dbus/v5"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
)

func hostServiceGroup() (string, error) {
	return "/system.slice/udm-iptv.service", nil
}

func TestManagerServiceOwnership(t *testing.T) {
	t.Parallel()
	const ours = "/system.slice/docker-ours.scope/system.slice/udm-iptv.service"
	for _, test := range []struct {
		name, process, manager string
		lookupErr              error
		allowed                bool
	}{
		{name: "nested firmware service", process: ours, manager: ours, allowed: true},
		{name: "nested firmware child", process: ours + "/proxy", manager: ours, allowed: true},
		{name: "other container", process: "/system.slice/docker-other.scope/system.slice/udm-iptv.service", manager: ours},
		{name: "unit name prefix", process: ours + "-other", manager: ours},
		{name: "inactive or missing unit", process: ours},
		{name: "root is not a service", process: ours, manager: "/"},
		{name: "bus socket missing", process: ours, lookupErr: os.ErrNotExist},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := fixtureRoot(t)
			writeFixture(t, root, "proc/42/comm", "improxy\n")
			writeFixture(t, root, "proc/42/cgroup", "0::"+test.process+"\n")
			linkFixture(t, root, "proc/42/ns/net", "net:[1]")
			err := check(t.Context(), os.DirFS(root), func() (string, error) { return test.manager, test.lookupErr })
			if test.allowed && err != nil {
				t.Fatal(err)
			}
			if !test.allowed && !errors.Is(err, errCompeting) {
				t.Fatalf("expected competing proxy, got %v", err)
			}
		})
	}
}

func TestNoProxyNeedsNoManager(t *testing.T) {
	t.Parallel()
	err := check(t.Context(), os.DirFS(fixtureRoot(t)), func() (string, error) {
		t.Fatal("systemd lookup without a competing process")
		return "", nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestMissingUnit(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{dbus.Error{Name: "org.freedesktop.systemd1.NoSuchUnit"}, true},
		{&dbus.Error{Name: "org.freedesktop.DBus.Error.UnknownObject"}, true},
		{dbus.Error{Name: "org.freedesktop.DBus.Error.AccessDenied"}, false},
		{os.ErrNotExist, false},
	} {
		if got := missingUnit(test.err); got != test.want {
			t.Errorf("missingUnit(%v) = %v, want %v", test.err, got, test.want)
		}
	}
}

func TestNativeState(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, state, want string
	}{
		{"enabled without running process", `{"services":{"igmpProxy":{"enabled":true}}}`, "native IGMP Proxy is enabled"},
		{"disabled", `{"services":{"igmpProxy":{"enabled":false}}}`, ""},
		{"absent", `{"services":{}}`, ""},
		{"null", `{"services":{"igmpProxy":null}}`, ""},
		{"snooping only", `{"services":{"igmpSnooping":{"enabled":true}}}`, ""},
		{"truncated state", `{"services":`, "decode UniFi"},
		{"wrong enabled type", `{"services":{"igmpProxy":{"enabled":"true"}}}`, "decode UniFi"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := fixtureRoot(t)
			writeFixture(t, root, statePath, test.state)
			assertCheck(t, os.DirFS(root), test.want)
		})
	}
}

func TestProcesses(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, comm, namespace, cgroup, want string
	}{
		{"native watchdog", "improxy", "net:[1]", "1:name=systemd:/os.slice/udapi-server.service\n", "PID 42"},
		{"foreign igmpproxy", "igmpproxy", "net:[1]", "0::/system.slice/igmpproxy.service\n", "another multicast proxy"},
		{"v4 managed proxy", "igmpproxy", "net:[1]", "1:name=systemd:/system.slice/udm-iptv.service\n", ""},
		{"v5 managed proxy", "improxy", "net:[1]", "0::/system.slice/udm-iptv.service\n", ""},
		{"our service subgroup", "improxy", "net:[1]", "0::/system.slice/udm-iptv.service/proxy\n", ""},
		{"similarly named service", "improxy", "net:[1]", "0::/system.slice/not-udm-iptv.service\n", "another multicast proxy"},
		{"nested container service sharing network", "improxy", "net:[1]", "0::/docker/example/system.slice/udm-iptv.service\n", "another multicast proxy"},
		{"unmanaged proxy", "improxy", "net:[1]", "0::/user.slice/session.scope\n", "another multicast proxy"},
		{"container proxy", "improxy", "net:[2]", "0::/docker/example\n", ""},
		{"unrelated daemon", "ubios-udapi-ser", "net:[1]", "0::/os.slice/udapi-server.service\n", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := fixtureRoot(t)
			writeFixture(t, root, "proc/42/comm", test.comm+"\n")
			writeFixture(t, root, "proc/42/cgroup", test.cgroup)
			linkFixture(t, root, "proc/42/ns/net", test.namespace)
			assertCheck(t, os.DirFS(root), test.want)
		})
	}
}

func TestExitedProcessAndCancellation(t *testing.T) {
	t.Parallel()
	root := fixtureRoot(t)
	// A PID can disappear between directory enumeration and reading comm.
	if err := os.Mkdir(filepath.Join(root, "proc/42"), 0o700); err != nil {
		t.Fatal(err)
	}
	assertCheck(t, os.DirFS(root), "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := check(ctx, os.DirFS(root), hostServiceGroup); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
}

func TestProcessExitingDuringTheScanIsSkippedAndOtherReadFailuresAreReported(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		failures map[string]error
		want     string
	}{
		{"name read after the process was reaped", map[string]error{"proc/42/comm": syscall.ESRCH}, ""},
		{"namespace read after the process was reaped", map[string]error{"proc/42/ns/net": syscall.ESRCH}, ""},
		{"ownership read after the process was reaped", map[string]error{"proc/42/cgroup": syscall.ESRCH}, ""},
		{"namespace denied and the process directory vanished", map[string]error{"proc/42/ns/net": syscall.EACCES, "proc/42": syscall.ENOENT}, ""},
		{"namespace denied for a running process", map[string]error{"proc/42/ns/net": syscall.EACCES}, "network namespace"},
		{"namespace denied and the process directory unreadable", map[string]error{"proc/42/ns/net": syscall.EACCES, "proc/42": syscall.EIO}, "network namespace"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root := fixtureRoot(t)
			writeFixture(t, root, "proc/42/comm", "improxy\n")
			writeFixture(t, root, "proc/42/cgroup", "0::/user.slice/session.scope\n")
			linkFixture(t, root, "proc/42/ns/net", "net:[1]")
			assertCheck(t, processFileSystemWithInjectedFailures{fixture: os.DirFS(root), failures: test.failures}, test.want)
		})
	}
}

type processFileSystemWithInjectedFailures struct {
	fixture  fs.FS
	failures map[string]error
}

func wrapFixtureFileSystemResult[T any](value T, err error) (T, error) {
	if err != nil {
		return value, fmt.Errorf("fixture: %w", err)
	}
	return value, nil
}

func (files processFileSystemWithInjectedFailures) Open(name string) (fs.File, error) {
	return wrapFixtureFileSystemResult(files.fixture.Open(name))
}

func (files processFileSystemWithInjectedFailures) failure(operation, name string) error {
	if err, ok := files.failures[name]; ok {
		return &fs.PathError{Op: operation, Path: name, Err: err}
	}
	return nil
}

func (files processFileSystemWithInjectedFailures) ReadFile(name string) ([]byte, error) {
	if err := files.failure("read", name); err != nil {
		return nil, err
	}
	return wrapFixtureFileSystemResult(fs.ReadFile(files.fixture, name))
}

func (files processFileSystemWithInjectedFailures) ReadLink(name string) (string, error) {
	if err := files.failure("readlink", name); err != nil {
		return "", err
	}
	return wrapFixtureFileSystemResult(fs.ReadLink(files.fixture, name))
}

func (files processFileSystemWithInjectedFailures) Lstat(name string) (fs.FileInfo, error) {
	if err := files.failure("lstat", name); err != nil {
		return nil, err
	}
	return wrapFixtureFileSystemResult(fs.Lstat(files.fixture, name))
}

func (files processFileSystemWithInjectedFailures) Stat(name string) (fs.FileInfo, error) {
	if err := files.failure("stat", name); err != nil {
		return nil, err
	}
	return wrapFixtureFileSystemResult(fs.Stat(files.fixture, name))
}

func TestReadFailuresAreNotReportedAsAvailable(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, path, want string }{
		{"native state", statePath, "read UniFi"},
		{"process ownership", "proc/42/cgroup", "service ownership"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := fixtureRoot(t)
			writeFixture(t, root, "proc/42/comm", "improxy\n")
			linkFixture(t, root, "proc/42/ns/net", "net:[1]")
			// A directory at a file path produces a read error, even as root.
			if err := os.MkdirAll(filepath.Join(root, test.path), 0o700); err != nil {
				t.Fatal(err)
			}
			assertCheck(t, os.DirFS(root), test.want)
		})
	}
}

func fixtureRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	linkFixture(t, root, "proc/self/ns/net", "net:[1]")
	return root
}

func writeFixture(t *testing.T, root, path, data string) {
	t.Helper()
	full := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := atomicfile.Write(full, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func linkFixture(t *testing.T, root, path, target string) {
	t.Helper()
	full := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, full); err != nil {
		t.Fatal(err)
	}
}

func assertCheck(t *testing.T, root fs.FS, want string) {
	t.Helper()
	err := check(t.Context(), root, hostServiceGroup)
	if want == "" {
		if err != nil {
			t.Fatal(err)
		}
	} else if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
}
