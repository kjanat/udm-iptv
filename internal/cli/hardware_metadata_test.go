package cli

import (
	"errors"
	"strings"
	"testing"

	"github.com/kjanat/udm-iptv/internal/config/configtest"
	"github.com/kjanat/udm-iptv/internal/device"
	"github.com/kjanat/udm-iptv/internal/telemetry"
)

var errUnreadableBoardIdentityFixture = errors.New("read board identity /etc/board.info: scan key=value lines: bufio.Scanner: token too long")

const deviceIdentityWarningPrefix = "read device identity: "

func TestHardwareMetadataSendsTheDeviceIdentityReadErrorAsATelemetryWarning(t *testing.T) {
	output := sendHardwareMetadata(t, errUnreadableBoardIdentityFixture)
	if !strings.Contains(output, deviceIdentityWarningPrefix+errUnreadableBoardIdentityFixture.Error()) {
		t.Fatalf("telemetry lost the device identity read error:\n%s", output)
	}
}

func TestHardwareMetadataSendsNoDeviceIdentityWarningAfterAReadableIdentity(t *testing.T) {
	output := sendHardwareMetadata(t, nil)
	if strings.Contains(output, deviceIdentityWarningPrefix) {
		t.Fatalf("telemetry reported a device identity read error for readable files:\n%s", output)
	}
}

func sendHardwareMetadata(t *testing.T, hardwareErr error) string {
	t.Helper()
	capture := captureTelemetry(t)
	value := configtest.Custom()
	value.Telemetry = value.Telemetry.WithRecordedReportingAnswer(true)
	value.Telemetry.Logs = true
	reporter, err := telemetry.New(value.Telemetry, "test", "", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	setHardwareMetadata(t.Context(), reporter, value, device.Hardware{Board: "UDMPRO", SysID: "ea15"}, hardwareErr)
	reporter.Warn(t.Context(), "hardware metadata delivery marker")
	reporter.Close()
	output := capture.output()
	if !strings.Contains(output, "hardware metadata delivery marker") {
		t.Fatalf("telemetry delivered no warning log:\n%s", output)
	}

	return output
}
