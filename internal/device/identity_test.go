package device

import (
	"bufio"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
)

var errBoardIdentityReadFixture = errors.New("board identity read failed after the first line")

func writeIdentityFixture(t *testing.T, name, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := atomicfile.Write(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func boardInfoOverTheScannerLimit() string {
	return "board.shortname=UDMSE\nboard.junk=" + strings.Repeat("x", bufio.MaxScanTokenSize) + "\nboard.sysid=ea2c\n"
}

func TestKeyValueParserReadsEveryKeyValueLineAndSkipsTheOthers(t *testing.T) {
	t.Parallel()
	fields, err := parseKeyValues(strings.NewReader("board.shortname = UDMPRO\nno separator\nboard.sysid=0xea15\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(fields) != 2 || fields["board.shortname"] != "UDMPRO" || fields["board.sysid"] != "0xea15" {
		t.Fatalf("fields = %v", fields)
	}
}

func TestKeyValueParserReportsAReadErrorAfterTheFirstLineAndReturnsNoFields(t *testing.T) {
	t.Parallel()
	fields, err := parseKeyValues(io.MultiReader(strings.NewReader("board.shortname=UDMPRO\n"), iotest.ErrReader(errBoardIdentityReadFixture)))
	if !errors.Is(err, errBoardIdentityReadFixture) || fields != nil {
		t.Fatalf("fields=%v err=%v", fields, err)
	}
}

func TestKeyValueParserReportsALineOverTheScannerLimitAndReturnsNoFields(t *testing.T) {
	t.Parallel()
	fields, err := parseKeyValues(strings.NewReader(boardInfoOverTheScannerLimit()))
	if !errors.Is(err, bufio.ErrTooLong) || fields != nil {
		t.Fatalf("fields=%v err=%v", fields, err)
	}
}

func TestHardwareFromFilesSkipsEveryUnreadableSourceReportsItsErrorAndUsesTheNextSource(t *testing.T) {
	t.Parallel()
	regularFile := writeIdentityFixture(t, "regular", "")
	sources := []boardIdentitySource{
		{filepath.Join(t.TempDir(), "missing"), "board.shortname", "board.sysid"},
		{t.TempDir(), "board.shortname", "board.sysid"},
		{filepath.Join(regularFile, "board.info"), "board.shortname", "board.sysid"},
		{writeIdentityFixture(t, "board.info", boardInfoOverTheScannerLimit()), "board.shortname", "board.sysid"},
		{writeIdentityFixture(t, "system.info", "shortname=UDMPRO\nsystemid=ea15\n"), "shortname", "systemid"},
	}
	hardware, err := hardwareFromFiles(sources)
	if hardware.Board != "UDMPRO" || hardware.SysID != "ea15" {
		t.Fatalf("hardware = %+v", hardware)
	}
	for _, want := range []error{syscall.EISDIR, syscall.ENOTDIR, bufio.ErrTooLong} {
		if !errors.Is(err, want) {
			t.Fatalf("error %v lacks %v", err, want)
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing source reported: %v", err)
	}
}

func TestHardwareFromFilesReportsNoErrorForMissingSources(t *testing.T) {
	t.Parallel()
	hardware, err := hardwareFromFiles([]boardIdentitySource{{filepath.Join(t.TempDir(), "missing"), "board.shortname", "board.sysid"}})
	if err != nil || hardware != (Hardware{}) {
		t.Fatalf("hardware=%+v err=%v", hardware, err)
	}
}

func TestFirmwareVersionReadReportsAnUnreadableFileAndIgnoresAMissingOne(t *testing.T) {
	t.Parallel()
	regularFile := writeIdentityFixture(t, "regular", "")
	for name, test := range map[string]struct {
		path    string
		want    string
		wantErr error
	}{
		"readable":   {writeIdentityFixture(t, "version", "UDMPRO.al324.v5.1.31.5acc35d.260819.1714\n"), "UDMPRO.al324.v5.1.31.5acc35d.260819.1714", nil},
		"missing":    {filepath.Join(t.TempDir(), "version"), "", nil},
		"unopenable": {filepath.Join(regularFile, "version"), "", syscall.ENOTDIR},
		"read error": {t.TempDir(), "", syscall.EISDIR},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := readBounded(test.path, versionFileLimit)
			if got != test.want || !errors.Is(err, test.wantErr) || (test.wantErr == nil) != (err == nil) {
				t.Fatalf("readBounded = %q, %v", got, err)
			}
		})
	}
}

func TestInspectHardwareReturnsTheReadableFieldsWithEveryIdentityAndVersionReadError(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	sources := []boardIdentitySource{
		{writeIdentityFixture(t, "board.info", boardInfoOverTheScannerLimit()), "board.shortname", "board.sysid"},
		{writeIdentityFixture(t, "system.info", "shortname=UDMPRO\nsystemid=ea15\n"), "shortname", "systemid"},
	}
	hardware, err := inspectHardware(t.Context(), sources, t.TempDir())
	if hardware != (Hardware{Board: "UDMPRO", SysID: "ea15"}) {
		t.Fatalf("hardware = %+v", hardware)
	}
	if !errors.Is(err, bufio.ErrTooLong) || !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("error = %v", err)
	}
}

func TestInspectHardwareReportsNoErrorForReadableFiles(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	sources := []boardIdentitySource{{writeIdentityFixture(t, "board.info", "board.shortname=UDMPRO\nboard.sysid=ea15\n"), "board.shortname", "board.sysid"}}
	hardware, err := inspectHardware(t.Context(), sources, writeIdentityFixture(t, "version", "UDMPRO.al324.v5.1.31.5acc35d.260819.1714\n"))
	if err != nil || hardware != (Hardware{Board: "UDMPRO", SysID: "ea15", Firmware: "5.1.31", Discovery: "UDMPRO.al324.v5.1.31.5acc35d.260819.1714"}) {
		t.Fatalf("hardware=%+v err=%v", hardware, err)
	}
}

func TestParseFirmwareLine(t *testing.T) {
	t.Parallel()
	firmware, discovery := parseFirmwareLine("UDMPRO.al324.v5.1.31.5acc35d.260819.1714")
	if firmware != "5.1.31" || discovery != "UDMPRO.al324.v5.1.31.5acc35d.260819.1714" {
		t.Fatalf("discovery line: firmware=%q discovery=%q", firmware, discovery)
	}
	firmware, discovery = parseFirmwareLine("5.1.31")
	if firmware != "5.1.31" || discovery != "" {
		t.Fatalf("version line: firmware=%q discovery=%q", firmware, discovery)
	}
	firmware, discovery = parseFirmwareLine("not-a-version")
	if firmware != "" || discovery != "" {
		t.Fatalf("rejected line: firmware=%q discovery=%q", firmware, discovery)
	}
}

func TestNormalizeSysID(t *testing.T) {
	t.Parallel()
	if got := NormalizeSysID("0xea15"); got != "ea15" {
		t.Fatalf("0xea15 = %q", got)
	}
	if got := NormalizeSysID("EA15"); got != "ea15" {
		t.Fatalf("EA15 = %q", got)
	}
	if got := NormalizeSysID("78:45:58:f8:ed:4f"); got != "" {
		t.Fatalf("accepted MAC %q", got)
	}
}

func TestKnownBoardMatchesWANTable(t *testing.T) {
	t.Parallel()
	for board := range wanByBoard {
		if !KnownBoard(board) {
			t.Fatalf("KnownBoard(%q) = false", board)
		}
	}
	if KnownBoard("UDM-Pro") || KnownBoard("UDMPROMAXX") {
		t.Fatal("hyphenated or unknown board accepted")
	}
}

func TestUbntDeviceInfoIgnoresOtherOptions(t *testing.T) {
	t.Parallel()
	if got := ubntDeviceInfo(t.Context(), "mac"); got != "" {
		t.Fatalf("mac option returned %q", got)
	}
	if got := ubntDeviceInfo(t.Context(), "summary"); got != "" {
		t.Fatalf("summary option returned %q", got)
	}
}
