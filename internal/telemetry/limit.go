package telemetry

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kjanat/udm-iptv/internal/filemode"
)

const (
	// rateRecordLimit bounds the read of a rate file's four-integer record.
	rateRecordLimit  = 128
	secondsPerMinute = 60
	secondsPerDay    = 86400
	// dailyBudgetFactor lets the daily cap span 120 one-minute windows,
	// covering bursts across the day without matching a strict perMinute*1440.
	dailyBudgetFactor = 120

	rateBudgetLockWaitLimit          = 250 * time.Millisecond
	rateBudgetLockRetryInterval      = 10 * time.Millisecond
	rateRecordFieldsInFixedWidthLine = 4
)

var (
	errRateMinute = errors.New("telemetry per-minute budget exhausted")
	errRateDay    = errors.New("telemetry daily budget exhausted")
)

type rateBudget struct {
	fd   int
	file *os.File
}

func openRateBudget(directory, kind string) (rateBudget, error) {
	fd, err := unix.Open(filepath.Join(directory, "telemetry-"+kind+".rate"), unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, filemode.PrivateFile)
	if err != nil {
		return rateBudget{}, fmt.Errorf("open telemetry budget: %w", err)
	}
	file := os.NewFile(uintptr(fd), "telemetry-rate")
	if err := lockExclusivelyWithinBoundedWait(fd); err != nil {
		_ = file.Close()

		return rateBudget{}, fmt.Errorf("lock telemetry budget: %w", err)
	}

	return rateBudget{fd: fd, file: file}, nil
}

func lockExclusivelyWithinBoundedWait(fd int) error {
	deadline := time.Now().Add(rateBudgetLockWaitLimit)
	for {
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		switch {
		case err == nil:
			return nil
		case !errors.Is(err, unix.EWOULDBLOCK) || !time.Now().Before(deadline):
			return fmt.Errorf("flock exclusively: %w", err)
		}
		time.Sleep(rateBudgetLockRetryInterval)
	}
}

func (b rateBudget) release() {
	_ = unix.Flock(b.fd, unix.LOCK_UN)
	_ = b.file.Close()
}

type stateFileRewrittenInPlaceUnderLock interface {
	WriteAt(content []byte, offset int64) (int, error)
	Truncate(size int64) error
	Sync() error
}

func rewriteStateFileInPlaceUnderLock(file stateFileRewrittenInPlaceUnderLock, content []byte) error {
	if _, err := file.WriteAt(content, 0); err != nil {
		return fmt.Errorf("write in place: %w", err)
	}
	if err := file.Truncate(int64(len(content))); err != nil {
		return fmt.Errorf("truncate after the written content: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync: %w", err)
	}

	return nil
}

type rateRecord struct {
	minute     int64
	usedMinute int
	day        int64
	usedDay    int
}

func (b rateBudget) read() (rateRecord, error) {
	content := make([]byte, rateRecordLimit)
	n, err := b.file.ReadAt(content, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return rateRecord{}, fmt.Errorf("read telemetry budget: %w", err)
	}

	return parseRateRecordFromFirstLineOrEmptyWindow(content[:n]), nil
}

func parseRateRecordFromFirstLineOrEmptyWindow(content []byte) rateRecord {
	firstLine, _, _ := bytes.Cut(content, []byte("\n"))
	fields := strings.Fields(string(firstLine))
	if len(fields) != rateRecordFieldsInFixedWidthLine {
		return rateRecord{}
	}
	minute, minuteErr := strconv.ParseInt(fields[0], 10, 64)
	usedMinute, usedMinuteErr := strconv.Atoi(fields[1])
	day, dayErr := strconv.ParseInt(fields[2], 10, 64)
	usedDay, usedDayErr := strconv.Atoi(fields[3])
	if errors.Join(minuteErr, usedMinuteErr, dayErr, usedDayErr) != nil || usedMinute < 0 || usedDay < 0 {
		return rateRecord{}
	}

	return rateRecord{minute: minute, usedMinute: usedMinute, day: day, usedDay: usedDay}
}

func (record rateRecord) fixedWidthLine() []byte {
	return fmt.Appendf(nil, "%20d %20d %20d %20d\n", record.minute, record.usedMinute, record.day, record.usedDay)
}

func (b rateBudget) write(record rateRecord) error {
	if err := rewriteStateFileInPlaceUnderLock(b.file, record.fixedWidthLine()); err != nil {
		return fmt.Errorf("rewrite telemetry budget: %w", err)
	}

	return nil
}

func (record rateRecord) rollOver(now time.Time) rateRecord {
	currentMinute, currentDay := now.Unix()/secondsPerMinute, now.Unix()/secondsPerDay
	if record.minute != currentMinute {
		record.minute, record.usedMinute = currentMinute, 0
	}
	if record.day != currentDay {
		record.day, record.usedDay = currentDay, 0
	}

	return record
}

func (record rateRecord) headroomReason(perMinute int) error {
	if record.usedMinute >= perMinute {
		return errRateMinute
	}
	if record.usedDay >= perMinute*dailyBudgetFactor {
		return errRateDay
	}

	return nil
}

func (record rateRecord) consume() rateRecord {
	record.usedMinute++
	record.usedDay++

	return record
}

// Sharing the budget across processes prevents daemon restart loops and DHCP
// hook invocations from resetting it. No identifiers or payloads are persisted.
func allowPersistedReason(directory, kind string, perMinute int, now time.Time) error {
	if err := os.MkdirAll(directory, filemode.PrivateDir); err != nil {
		return fmt.Errorf("create telemetry budget directory: %w", err)
	}
	budget, err := openRateBudget(directory, kind)
	if err != nil {
		return err
	}
	defer budget.release()
	record, err := budget.read()
	if err != nil {
		return err
	}
	record = record.rollOver(now)
	if err := record.headroomReason(perMinute); err != nil {
		return err
	}

	return budget.write(record.consume())
}
