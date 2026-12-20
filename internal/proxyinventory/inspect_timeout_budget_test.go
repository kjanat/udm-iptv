package proxyinventory

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
)

const (
	debianIgmpproxyHelpOutput = "Usage: igmpproxy [-h] [-n] [-d] [-v [-v]] <configfile>\n\n" +
		"   -h   Display this help screen\n" +
		"   -n   Do not run as a daemon\n" +
		"   -d   Run in debug mode. Output all messages on stderr. Implies -n.\n" +
		"   -v   Be verbose. Give twice to see even debug messages.\n\n" +
		"igmpproxy 0.3\n"
	fakeImproxyUsageOutput    = "usage: improxy [-v]\n  -v show version\n"
	fakeImproxyPackageVersion = "1.1-19+g5a9d153d10e1"
)

type fakeProxyCommands struct {
	discoveredImproxyPath, discoveredIgmpproxyPath string
	scriptByDiscoveredProxyPath                    map[string]string
}

type queryStartWithRemainingProxyBudget struct {
	commandLine          []string
	remainingProxyBudget time.Duration
}

func writeExecutableFakeScript(t *testing.T, path, script string) {
	t.Helper()
	if err := atomicfile.Write(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
}

// Go links the fake proxy outputs, flag strings included, into the .rodata of the test binary.
func installFakeProxyCommandsOnPath(t *testing.T) fakeProxyCommands {
	t.Helper()
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	pathDirectory, scriptDirectory := t.TempDir(), t.TempDir()
	commands := fakeProxyCommands{
		discoveredImproxyPath:       filepath.Join(pathDirectory, "improxy"),
		discoveredIgmpproxyPath:     filepath.Join(pathDirectory, "igmpproxy"),
		scriptByDiscoveredProxyPath: map[string]string{},
	}
	for discoveredPath, script := range map[string]string{
		commands.discoveredImproxyPath:   "printf '%s' '" + fakeImproxyUsageOutput + "' >&2\nexec '" + sleep + "' 60\n",
		commands.discoveredIgmpproxyPath: "[ \"$*\" = -h ] || exit 1\nprintf '%s' '" + debianIgmpproxyHelpOutput + "' >&2\n",
	} {
		if err := os.Symlink(testBinary, discoveredPath); err != nil {
			t.Fatal(err)
		}
		scriptPath := filepath.Join(scriptDirectory, filepath.Base(discoveredPath))
		writeExecutableFakeScript(t, scriptPath, script)
		commands.scriptByDiscoveredProxyPath[discoveredPath] = scriptPath
	}
	writeExecutableFakeScript(t, filepath.Join(pathDirectory, "dpkg-query"),
		"if [ \"$*\" = '-S "+commands.discoveredImproxyPath+"' ]\nthen\n\tprintf 'improxy: %s\\n' \"$2\"\n"+
			"elif [ \"$*\" = '-W -f=${Version} improxy' ]\nthen\n\tprintf '%s' '"+fakeImproxyPackageVersion+"'\n"+
			"else\n\tprintf 'dpkg-query: no path found matching pattern %s\\n' \"$*\" >&2\n\texit 1\nfi\n")
	t.Setenv("PATH", pathDirectory)
	return commands
}

func TestInspectGivesEveryProxyItsOwnQueryBudget(t *testing.T) {
	commands := installFakeProxyCommandsOnPath(t)
	var queryStarts []queryStartWithRemainingProxyBudget
	recordRemainingProxyBudgetThenQueryFakeScript := func(ctx context.Context, binary string, args ...string) (string, error) {
		deadline, _ := ctx.Deadline()
		queryStarts = append(queryStarts, queryStartWithRemainingProxyBudget{
			commandLine:          append([]string{filepath.Base(binary)}, args...),
			remainingProxyBudget: time.Until(deadline),
		})
		if script, isFakeProxy := commands.scriptByDiscoveredProxyPath[binary]; isFakeProxy {
			binary = script
		}
		return query(ctx, binary, args...)
	}
	started := time.Now()
	inventory := inspectEveryAvailableProxyWithinItsOwnTimeout(context.Background(), t.TempDir(), recordRemainingProxyBudgetThenQueryFakeScript)
	if elapsed := time.Since(started); elapsed > MaximumInspectDuration {
		t.Errorf("Inspect took %s, longer than MaximumInspectDuration %s", elapsed, MaximumInspectDuration)
	}
	assertQueryCommandLinesInOrder(t, queryStarts, [][]string{
		{"improxy", "-v"},
		{"dpkg-query", "-S", commands.discoveredImproxyPath},
		{"dpkg-query", "-W", "-f=${Version}", "improxy"},
		{"igmpproxy", "-h"},
		{"dpkg-query", "-S", commands.discoveredIgmpproxyPath},
	})
	assertQueriesAfterTheHungImproxyVersionQueryKeptTheirOwnBudget(t, queryStarts)
	assertInventoryAfterTheHungImproxyVersionQuery(t, inventory)
}

func assertQueryCommandLinesInOrder(t *testing.T, queryStarts []queryStartWithRemainingProxyBudget, wantCommandLines [][]string) {
	t.Helper()
	if len(queryStarts) != len(wantCommandLines) {
		t.Fatalf("queries = %+v, want command lines %q", queryStarts, wantCommandLines)
	}
	for index, want := range wantCommandLines {
		if !slices.Equal(queryStarts[index].commandLine, want) {
			t.Fatalf("query %d = %q, want %q", index, queryStarts[index].commandLine, want)
		}
	}
}

func assertQueriesAfterTheHungImproxyVersionQueryKeptTheirOwnBudget(t *testing.T, queryStarts []queryStartWithRemainingProxyBudget) {
	t.Helper()
	for _, packageQuery := range queryStarts[1:3] {
		if packageQuery.remainingProxyBudget < queryTimeout {
			t.Errorf("%q after the timed-out improxy -v started with %s of its proxy budget left, less than its own query timeout %s",
				packageQuery.commandLine, packageQuery.remainingProxyBudget, queryTimeout)
		}
	}
	if igmpproxyVersionQuery := queryStarts[3]; igmpproxyVersionQuery.remainingProxyBudget <= perProxyInspectionTimeout-queryTimeout {
		t.Errorf("igmpproxy -h started with %s of its proxy budget left: improxy spent part of the %s igmpproxy budget",
			igmpproxyVersionQuery.remainingProxyBudget, perProxyInspectionTimeout)
	}
}

func assertInventoryAfterTheHungImproxyVersionQuery(t *testing.T, inventory Inventory) {
	t.Helper()
	improxy := inventory.Find("improxy")
	if improxy.Version != "" || !slices.Equal(improxy.MetadataErrors, []string{"version query: signal: killed"}) {
		t.Errorf("hung improxy version query = %+v", improxy)
	}
	if improxy.Package != "improxy" || improxy.PackageVersion != fakeImproxyPackageVersion {
		t.Errorf("package query after a timed-out version query = %+v", improxy)
	}
	igmpproxy := inventory.Find("igmpproxy")
	if igmpproxy.Version != "0.3" || igmpproxy.VersionSource != "help-output" || len(igmpproxy.MetadataErrors) != 0 {
		t.Errorf("igmpproxy version query = %+v", igmpproxy)
	}
}
