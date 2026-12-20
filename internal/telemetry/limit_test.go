package telemetry

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

func TestPersistedBudgetReasons(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	minute, day := now.Unix()/secondsPerMinute, now.Unix()/secondsPerDay
	for _, test := range []struct {
		name, content string
		want          error
	}{
		{"minute", fmt.Sprintf("%d 5 %d 5", minute, day), errRateMinute},
		{"day", fmt.Sprintf("%d 0 %d 600", minute, day), errRateDay},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "telemetry-errors.rate")
			if err := atomicfile.Write(path, []byte(test.content), filemode.PrivateFile); err != nil {
				t.Fatal(err)
			}
			if err := allowPersistedReason(dir, "errors", 5, now); !errors.Is(err, test.want) {
				t.Fatalf("budget rejection = %v, want %v", err, test.want)
			}
			content, err := os.ReadFile(path)
			if err != nil || string(content) != test.content {
				t.Fatalf("rejection altered budget: %q, %v", content, err)
			}
		})
	}
}

func TestPersistedBudgetStorageReasons(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, want string }{
		{"directory", "create telemetry budget directory"},
		{"open", "open telemetry budget"},
		{"lock", "lock telemetry budget"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dir := brokenBudgetStorage(t, test.name)
			if err := allowPersistedReason(dir, "errors", 5, time.Now()); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("storage rejection = %v, want %s", err, test.want)
			}
		})
	}
}

func brokenBudgetStorage(t *testing.T, fault string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "telemetry-errors.rate")
	switch fault {
	case "directory":
		if err := atomicfile.Write(path, nil, filemode.PrivateFile); err != nil {
			t.Fatal(err)
		}
		dir = filepath.Join(path, "child")
	case "open":
		if err := os.Mkdir(path, filemode.PrivateDir); err != nil {
			t.Fatal(err)
		}
	case "lock":
		budget, err := openRateBudget(dir, "errors")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(budget.release)
	}
	return dir
}

func readPersistedRateRecordForTest(t *testing.T, directory string) rateRecord {
	t.Helper()
	budget, err := openRateBudget(directory, "errors")
	if err != nil {
		t.Fatal(err)
	}
	defer budget.release()
	record, err := budget.read()
	if err != nil {
		t.Fatal(err)
	}

	return record
}

func writeRateFileContentForTest(t *testing.T, directory string, content []byte) {
	t.Helper()
	if err := atomicfile.Write(filepath.Join(directory, "telemetry-errors.rate"), content, filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}
}

func TestPersistedBudgetRestartsWindowsStoredAheadOfTheSteppedBackClock(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	minute, day := now.Unix()/secondsPerMinute, now.Unix()/secondsPerDay
	for _, test := range []struct {
		name                    string
		storedMinute, storedDay int64
		wantUsedDay             int
	}{
		{"minute ahead within the same day", minute + 30, day, 8},
		{"minute and day ahead by three days", minute + 3*secondsPerDay/secondsPerMinute, day + 3, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeRateFileContentForTest(t, dir, fmt.Appendf(nil, "%d 5 %d 7\n", test.storedMinute, test.storedDay))
			if err := allowPersistedReason(dir, "errors", 5, now); err != nil {
				t.Fatalf("budget after the clock stepped back = %v, want allowed", err)
			}
			want := rateRecord{minute: minute, usedMinute: 1, day: day, usedDay: test.wantUsedDay}
			if got := readPersistedRateRecordForTest(t, dir); got != want {
				t.Fatalf("persisted budget = %+v, want %+v", got, want)
			}
		})
	}
}

func TestPersistedBudgetTreatsAMalformedRecordAsAnEmptyWindowAndRewritesIt(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	minute, day := now.Unix()/secondsPerMinute, now.Unix()/secondsPerDay
	for _, test := range []struct{ name, content string }{
		{"short record", "123 4"},
		{"words", "broken budget"},
		{"negative minute counter", fmt.Sprintf("%d -1 %d 0\n", minute, day)},
		{"negative day counter", fmt.Sprintf("%d 0 %d -1\n", minute, day)},
		{"five fields", fmt.Sprintf("%d 5 %d 5 5\n", minute, day)},
		{"three fields", fmt.Sprintf("%d 5 %d\n", minute, day)},
		{"empty first line", fmt.Sprintf("\n%d 0 %d 0\n", minute, day)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeRateFileContentForTest(t, dir, []byte(test.content))
			if err := allowPersistedReason(dir, "errors", 5, now); err != nil {
				t.Fatalf("budget over a malformed record = %v, want allowed", err)
			}
			want := rateRecord{minute: minute, usedMinute: 1, day: day, usedDay: 1}
			if got := readPersistedRateRecordForTest(t, dir); got != want {
				t.Fatalf("rewritten budget = %+v, want %+v", got, want)
			}
		})
	}
}

func TestPersistedBudgetWaitsForAHookProcessToReleaseTheLock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	holder, err := openRateBudget(dir, "errors")
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(50 * time.Millisecond)
		holder.release()
		close(released)
	}()
	if err := allowPersistedReason(dir, "errors", 5, time.Now()); err != nil {
		t.Fatalf("budget under brief lock contention = %v, want allowed", err)
	}
	<-released
}

func TestPersistedBudgetHealsEveryStateLeftByACrashBetweenTruncateAndWrite(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	minute, day := now.Unix()/secondsPerMinute, now.Unix()/secondsPerDay
	reference := t.TempDir()
	for range 3 {
		if err := allowPersistedReason(reference, "errors", 5, now); err != nil {
			t.Fatal(err)
		}
	}
	written, err := os.ReadFile(filepath.Join(reference, "telemetry-errors.rate"))
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range [][]byte{written, fmt.Appendf(nil, "%d 3 %d 3\n", minute, day)} {
		for length := range len(record) + 1 {
			requireBudgetAllowedOverRecordPrefix(t, record[:length], now)
		}
	}
}

func requireBudgetAllowedOverRecordPrefix(t *testing.T, prefix []byte, now time.Time) {
	t.Helper()
	minute, day := now.Unix()/secondsPerMinute, now.Unix()/secondsPerDay
	dir := t.TempDir()
	writeRateFileContentForTest(t, dir, prefix)
	if err := allowPersistedReason(dir, "errors", 5, now); err != nil {
		t.Fatalf("budget over the record prefix %q = %v, want allowed", prefix, err)
	}
	got := readPersistedRateRecordForTest(t, dir)
	if got.minute != minute || got.day != day || got.usedMinute < 1 || got.usedMinute > 4 {
		t.Fatalf("budget over the record prefix %q = %+v", prefix, got)
	}
}

func TestPersistedBudgetRewriteLeavesAConcurrentReaderAWholeRecord(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	const generousBudgetPerMinute = 1 << 20
	if err := allowPersistedReason(dir, "errors", generousBudgetPerMinute, now); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "telemetry-errors.rate")
	stop := make(chan struct{})
	observedPartialContent := make(chan string, 1)
	go func() {
		defer close(observedPartialContent)
		for {
			select {
			case <-stop:
				return
			default:
			}
			content, err := os.ReadFile(path)
			firstLine, _, _ := strings.Cut(string(content), "\n")
			if err != nil || len(strings.Fields(firstLine)) != 4 {
				observedPartialContent <- string(content)
				return
			}
		}
	}()
	for range 300 {
		if err := allowPersistedReason(dir, "errors", generousBudgetPerMinute, now); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	if content, observed := <-observedPartialContent; observed {
		t.Fatalf("a concurrent reader saw partial budget content %q", content)
	}
}

func TestPersistedBudgetGivesUpOnALockHeldPastTheWaitLimitAsStateLocked(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	holder, err := openRateBudget(dir, "errors")
	if err != nil {
		t.Fatal(err)
	}
	defer holder.release()
	started := time.Now()
	err = allowPersistedReason(dir, "errors", 5, started)
	if waited := time.Since(started); waited < rateBudgetLockWaitLimit {
		t.Fatalf("budget gave up after %v, want at least %v", waited, rateBudgetLockWaitLimit)
	}
	if got := classifyDeliveryFailureByErrorIdentity(err); got != deliveryFailureStateLocked {
		t.Fatalf("held lock error %v classified as %q, want %q", err, got, deliveryFailureStateLocked)
	}
}

func TestExclusiveLockReportsAFailureOtherThanContentionAtOnce(t *testing.T) {
	t.Parallel()
	started := time.Now()
	if err := lockExclusivelyWithinBoundedWait(-1); !errors.Is(err, unix.EBADF) {
		t.Fatalf("lock of an invalid descriptor = %v, want EBADF", err)
	}
	if waited := time.Since(started); waited >= rateBudgetLockWaitLimit {
		t.Fatalf("lock of an invalid descriptor waited %v", waited)
	}
}

func TestPersistedBudgetRewritesAStaleLongerFileToOneFixedWidthLine(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	minute, day := now.Unix()/secondsPerMinute, now.Unix()/secondsPerDay
	dir := t.TempDir()
	stale := fmt.Appendf(nil, "%d 2 %d 2\n%s", minute, day, strings.Repeat("stale ", 40))
	writeRateFileContentForTest(t, dir, stale)
	if err := allowPersistedReason(dir, "errors", 5, now); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(dir, "telemetry-errors.rate"))
	if err != nil {
		t.Fatal(err)
	}
	want := (rateRecord{minute: minute, usedMinute: 3, day: day, usedDay: 3}).fixedWidthLine()
	if string(content) != string(want) {
		t.Fatalf("rewritten budget = %q, want %q", content, want)
	}
	if len(want) != len((rateRecord{minute: -1 << 63, usedMinute: 1<<63 - 1, day: -1 << 63, usedDay: 1<<63 - 1}).fixedWidthLine()) {
		t.Fatal("fixed-width budget lines differ in length")
	}
}

func TestPersistedBudgetIgnoresBytesAfterTheFirstLine(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	minute, day := now.Unix()/secondsPerMinute, now.Unix()/secondsPerDay
	dir := t.TempDir()
	writeRateFileContentForTest(t, dir, fmt.Appendf(nil, "%d 2 %d 2\n%d 9 %d 9\n", minute, day, minute, day))
	if err := allowPersistedReason(dir, "errors", 5, now); err != nil {
		t.Fatal(err)
	}
	want := rateRecord{minute: minute, usedMinute: 3, day: day, usedDay: 3}
	if got := readPersistedRateRecordForTest(t, dir); got != want {
		t.Fatalf("budget = %+v, want %+v", got, want)
	}
}

func TestRateBudgetReportsReadAndWriteFailuresOfTheDescriptor(t *testing.T) {
	t.Parallel()
	budget, err := openRateBudget(t.TempDir(), "errors")
	if err != nil {
		t.Fatal(err)
	}
	budget.release()
	if _, err := budget.read(); err == nil || !strings.Contains(err.Error(), "read telemetry budget") {
		t.Fatalf("read of a closed budget = %v", err)
	}
	if err := budget.write(rateRecord{}); err == nil || !strings.Contains(err.Error(), "rewrite telemetry budget: write in place") {
		t.Fatalf("write of a closed budget = %v", err)
	}
}

var errInjectedStateFileFailure = errors.New("injected state file failure")

type stateFileFailingAtOneStep struct {
	failingStep string
	steps       []string
}

func (file *stateFileFailingAtOneStep) step(name string) error {
	file.steps = append(file.steps, name)
	if file.failingStep == name {
		return errInjectedStateFileFailure
	}

	return nil
}

func (file *stateFileFailingAtOneStep) WriteAt(content []byte, offset int64) (int, error) {
	if err := file.step(fmt.Sprintf("write %d bytes at %d", len(content), offset)); err != nil {
		return 0, err
	}

	return len(content), nil
}

func (file *stateFileFailingAtOneStep) Truncate(size int64) error {
	return file.step(fmt.Sprintf("truncate to %d", size))
}

func (file *stateFileFailingAtOneStep) Sync() error {
	return file.step("sync")
}

func TestStateFileRewriteWritesTruncatesAndSyncsInOrder(t *testing.T) {
	t.Parallel()
	file := &stateFileFailingAtOneStep{}
	if err := rewriteStateFileInPlaceUnderLock(file, []byte("content\n")); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(file.steps, ", "), "write 8 bytes at 0, truncate to 8, sync"; got != want {
		t.Fatalf("rewrite steps = %s, want %s", got, want)
	}
}

func TestStateFileRewriteReportsEachFailingStep(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ failingStep, want string }{
		{"write 8 bytes at 0", "write in place"},
		{"truncate to 8", "truncate after the written content"},
		{"sync", "sync"},
	} {
		t.Run(test.failingStep, func(t *testing.T) {
			t.Parallel()
			file := &stateFileFailingAtOneStep{failingStep: test.failingStep}
			err := rewriteStateFileInPlaceUnderLock(file, []byte("content\n"))
			if !errors.Is(err, errInjectedStateFileFailure) || !strings.HasPrefix(err.Error(), test.want+": ") {
				t.Fatalf("rewrite failing at %s = %v, want %s", test.failingStep, err, test.want)
			}
			if file.steps[len(file.steps)-1] != test.failingStep {
				t.Fatalf("rewrite continued after the failing %s: %v", test.failingStep, file.steps)
			}
		})
	}
}
