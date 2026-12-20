package device

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const (
	infoFirmware                    = "firmware"
	versionFileLimit                = 128
	ubntInfoTimeout                 = 2 * time.Second
	ubntDeviceInfoQueriesPerInspect = 3
	sysIDLength                     = 4
)

// MaximumInspectDuration is how long Inspect runs when every ubnt-device-info
// query reaches its timeout.
const MaximumInspectDuration = ubntDeviceInfoQueriesPerInspect * ubntInfoTimeout

var (
	firmwareVersion   = regexp.MustCompile(`^[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}$`)
	firmwareDiscovery = regexp.MustCompile(`^[A-Z][A-Z0-9]{1,15}\.[a-z][a-z0-9]{1,15}\.v[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9a-f]{7,40}\.[0-9]{6}\.[0-9]{4}$`)
	discoveryVersion  = regexp.MustCompile(`\.v([0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3})\.`)
)

// Hardware is this console's board, subsystem id and firmware.
type Hardware struct {
	Board, SysID, Firmware, Discovery string
}

// KnownBoard reports whether name is a recognized UniFi board.
func KnownBoard(name string) bool {
	_, ok := wanByBoard[strings.ToUpper(strings.TrimSpace(name))]

	return ok
}

// ValidFirmware reports whether value is a three-part firmware version.
func ValidFirmware(value string) bool {
	return firmwareVersion.MatchString(value)
}

// ValidDiscovery reports whether value is a UniFi firmware discovery string.
func ValidDiscovery(value string) bool {
	return firmwareDiscovery.MatchString(value)
}

// NormalizeSysID returns a four-digit hex subsystem id.
func NormalizeSysID(value string) string {
	value = strings.ToLower(strings.TrimPrefix(strings.Trim(strings.TrimSpace(value), `"'`), "0x"))
	if len(value) != sysIDLength {
		return ""
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return ""
		}
	}

	return value
}

type boardIdentitySource struct {
	path, boardKey, sysIDKey string
}

var boardIdentitySources = []boardIdentitySource{
	{"/etc/board.info", "board.shortname", "board.sysid"},
	{"/proc/ubnthal/system.info", "shortname", "systemid"},
}

const firmwareVersionPath = "/usr/lib/version"

// Inspect reads board files, /usr/lib/version, and ubnt-device-info when a
// field is missing. It skips an identity file it fails to read and returns
// that read error with the fields of the other sources.
func Inspect(ctx context.Context) (Hardware, error) {
	return inspectHardware(ctx, boardIdentitySources, firmwareVersionPath)
}

func inspectHardware(ctx context.Context, sources []boardIdentitySource, versionPath string) (Hardware, error) {
	hw, sourceErr := hardwareFromFiles(sources)
	version, versionErr := readBounded(versionPath, versionFileLimit)
	firmware, discovery := parseFirmwareLine(version)
	if hw.Firmware == "" {
		hw.Firmware = firmware
	}
	if hw.Discovery == "" {
		hw.Discovery = discovery
	}
	if hw.Discovery == "" {
		firmware, discovery = parseFirmwareLine(ubntDeviceInfo(ctx, "firmware_discovery"))
		hw.Discovery = discovery
		if hw.Firmware == "" {
			hw.Firmware = firmware
		}
	}
	if hw.Firmware == "" {
		firmware, _ = parseFirmwareLine(ubntDeviceInfo(ctx, infoFirmware))
		hw.Firmware = firmware
	}
	if hw.SysID == "" {
		hw.SysID = NormalizeSysID(ubntDeviceInfo(ctx, "subsystem_id"))
	}

	return hw, errors.Join(sourceErr, versionErr)
}

func hardwareFromFiles(sources []boardIdentitySource) (Hardware, error) {
	var hw Hardware
	var readErrs []error
	for _, source := range sources {
		fields, err := readKeyValues(source.path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			readErrs = append(readErrs, err)

			continue
		}
		if hw.Board == "" {
			hw.Board = strings.Trim(strings.TrimSpace(fields[source.boardKey]), `"'`)
		}
		if hw.SysID == "" {
			hw.SysID = NormalizeSysID(fields[source.sysIDKey])
		}
		if hw.Board != "" && hw.SysID != "" {
			break
		}
	}

	return hw, errors.Join(readErrs...)
}

func readKeyValues(path string) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open board identity: %w", err)
	}
	defer func() { _ = file.Close() }()
	fields, err := parseKeyValues(file)
	if err != nil {
		return nil, fmt.Errorf("read board identity %s: %w", path, err)
	}

	return fields, nil
}

func parseKeyValues(reader io.Reader) (map[string]string, error) {
	fields := map[string]string{}
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		key, value, found := strings.Cut(scanner.Text(), "=")
		if found {
			fields[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan key=value lines: %w", err)
	}

	return fields, nil
}

func readBounded(path string, limit int) (string, error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("open firmware version: %w", err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)))
	if err != nil {
		return "", fmt.Errorf("read firmware version: %w", err)
	}

	return strings.TrimSpace(string(data)), nil
}

func parseFirmwareLine(line string) (string, string) {
	line = strings.TrimSpace(line)
	if ValidDiscovery(line) {
		return firmwareFromDiscovery(line), line
	}
	if ValidFirmware(line) {
		return line, ""
	}

	return "", ""
}

func firmwareFromDiscovery(value string) string {
	match := discoveryVersion.FindStringSubmatch(value)
	if len(match) != 2 {
		return ""
	}

	return match[1]
}

func ubntDeviceInfo(ctx context.Context, option string) string {
	switch option {
	case infoFirmware, "firmware_discovery", "subsystem_id":
	default:
		return ""
	}
	if ctx == nil || ctx.Err() != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, ubntInfoTimeout)
	defer cancel()
	bin, err := exec.LookPath("ubnt-device-info")
	if err != nil {
		return ""
	}
	cmd := exec.CommandContext(ctx, bin, option)
	cmd.Stderr = io.Discard
	out, err := cmd.Output()
	if err != nil || len(out) > versionFileLimit {
		return ""
	}

	return strings.TrimSpace(string(out))
}
