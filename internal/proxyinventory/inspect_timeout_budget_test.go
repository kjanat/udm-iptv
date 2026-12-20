package proxyinventory

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	debianIgmpproxyHelpOutput = "Usage: igmpproxy [-h] [-n] [-d] [-v [-v]] <configfile>\n\n" +
		"   -h   Display this help screen\n" +
		"   -n   Do not run as a daemon\n" +
		"   -d   Run in debug mode. Output all messages on stderr. Implies -n.\n" +
		"   -v   Be verbose. Give twice to see even debug messages.\n\n" +
		"igmpproxy 0.3\n"
	fakeImproxyUsageOutput         = "usage: improxy [-v]\n  -v show version\n"
	fakeImproxyPackageVersion      = "1.1-19+g5a9d153d10e1"
	fakeDpkgQueryDelayBeforeAnswer = 600 * time.Millisecond
)

func TestMain(m *testing.M) {
	switch filepath.Base(os.Args[0]) {
	case "improxy":
		_, _ = fmt.Fprint(os.Stderr, fakeImproxyUsageOutput)
		time.Sleep(time.Minute)
		os.Exit(1)
	case "igmpproxy":
		if !slices.Equal(os.Args[1:], []string{"-h"}) {
			os.Exit(1)
		}
		_, _ = fmt.Fprint(os.Stderr, debianIgmpproxyHelpOutput)
		os.Exit(0)
	case "dpkg-query":
		os.Exit(runFakeDpkgQuery(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func runFakeDpkgQuery(args []string) int {
	switch {
	case len(args) == 2 && args[0] == "-S" && filepath.Base(args[1]) == "improxy":
		time.Sleep(fakeDpkgQueryDelayBeforeAnswer)
		_, _ = fmt.Printf("improxy: %s\n", args[1])
		return 0
	case slices.Equal(args, []string{"-W", "-f=${Version}", "improxy"}):
		time.Sleep(fakeDpkgQueryDelayBeforeAnswer)
		_, _ = fmt.Print(fakeImproxyPackageVersion)
		return 0
	}
	_, _ = fmt.Fprintf(os.Stderr, "dpkg-query: no path found matching pattern %s\n", strings.Join(args, " "))
	return 1
}

func installFakeProxyCommandsOnPath(t *testing.T) {
	t.Helper()
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	for _, name := range []string{"improxy", "igmpproxy", "dpkg-query"} {
		if err := os.Symlink(testBinary, filepath.Join(directory, name)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", directory)
}

func TestInspectGivesEveryProxyItsOwnQueryBudget(t *testing.T) {
	installFakeProxyCommandsOnPath(t)
	started := time.Now()
	inventory := Inspect(context.Background(), t.TempDir())
	if elapsed := time.Since(started); elapsed > MaximumInspectDuration {
		t.Errorf("Inspect took %s, longer than MaximumInspectDuration %s", elapsed, MaximumInspectDuration)
	}
	improxy := inventory.Find("improxy")
	if improxy.Version != "" || !slices.Equal(improxy.MetadataErrors, []string{"version query: signal: killed"}) {
		t.Errorf("hung improxy version query = %+v", improxy)
	}
	if improxy.Package != "improxy" || improxy.PackageVersion != fakeImproxyPackageVersion {
		t.Errorf("package query after a timed-out version query lost its own timeout: %+v", improxy)
	}
	igmpproxy := inventory.Find("igmpproxy")
	if igmpproxy.Version != "0.3" || igmpproxy.VersionSource != "help-output" || len(igmpproxy.MetadataErrors) != 0 {
		t.Errorf("igmpproxy version query lost its budget to improxy: %+v", igmpproxy)
	}
}
