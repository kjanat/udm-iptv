package config

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
)

func TestTelemetryDefaultsAndExistingChoice(t *testing.T) {
	value := withPorts(Default())
	if value.Telemetry.Enabled || value.Telemetry.RemoteReportingConsented() || value.Telemetry.Consent != TelemetryConsentUnanswered {
		t.Fatal("new configuration must leave remote reporting off and unanswered")
	}
	value.Telemetry = value.Telemetry.WithRecordedReportingAnswer(false)
	path := filepath.Join(t.TempDir(), "config.json")
	if err := Save(path, value); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Telemetry.Enabled {
		t.Fatal("existing opt-out lost")
	}
	selected, err := FromProfile("tweak", loaded)
	if err != nil || selected.Telemetry.Enabled {
		t.Fatal("profile switch lost opt-out")
	}
}

func TestOmittedTelemetryUsesDefaults(t *testing.T) {
	t.Parallel()
	want := defaultTelemetry()
	for _, testCase := range []struct {
		name string
		raw  string
	}{
		{name: "missing", raw: `{"profile":"custom","wan":{"interface":"eth8","vlan":0,"vlanInterface":"iptv"},"lan":{"interfaces":["br0"]},"proxy":{"program":"improxy","igmpVersion":3}}`},
		{name: "empty", raw: `{"profile":"custom","wan":{"interface":"eth8","vlan":0,"vlanInterface":"iptv"},"lan":{"interfaces":["br0"]},"proxy":{"program":"improxy","igmpVersion":3},"telemetry":{}}`},
		{name: "null", raw: `{"profile":"custom","wan":{"interface":"eth8","vlan":0,"vlanInterface":"iptv"},"lan":{"interfaces":["br0"]},"proxy":{"program":"improxy","igmpVersion":3},"telemetry":null}`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			value, err := decodeConfig([]byte(testCase.raw))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(value.Telemetry, want) {
				t.Fatalf("telemetry = %+v, want %+v", value.Telemetry, want)
			}
		})
	}
	partial, err := decodeConfig([]byte(`{"profile":"custom","wan":{"interface":"eth8","vlan":0,"vlanInterface":"iptv"},"lan":{"interfaces":["br0"]},"proxy":{"program":"improxy","igmpVersion":3},"telemetry":{"enabled":false}}`))
	if err != nil {
		t.Fatal(err)
	}
	wantOff := want
	wantOff.Enabled = false
	if !reflect.DeepEqual(partial.Telemetry, wantOff) {
		t.Fatalf("partial overlay = %+v, want %+v", partial.Telemetry, wantOff)
	}
}

func TestMigratedConfigurationLeavesRemoteReportingOff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.conf")
	// The packaging always wrote IPTV_WAN_RANGES, and igmpproxy needs a source
	// prefix, so a realistic legacy file carries one.
	legacy := "IPTV_WAN_INTERFACE=eth8\nIPTV_WAN_RANGES=213.75.0.0/16\n"
	if err := atomicfile.Write(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	value, err := ImportLegacy(path)
	if err != nil {
		t.Fatal(err)
	}
	if value.Telemetry.Enabled || value.Telemetry.RemoteReportingConsented() || value.Telemetry.Consent != TelemetryConsentUnanswered {
		t.Fatal("migration enabled remote reporting")
	}
}

func TestMigratedConfigurationHonoursReportingAnswerSetAheadOfTheUpgrade(t *testing.T) {
	t.Parallel()
	everyCategory := Telemetry{Consent: TelemetryConsentGranted, Enabled: true, Errors: true, Logs: true, Metrics: true, Tracing: true, Presets: true, NetworkIdentity: true, TraceRate: DefaultTraceRate}
	if everyCategory != Default().Telemetry.WithRecordedReportingAnswer(true) {
		t.Fatalf("a wizard yes selects %+v", Default().Telemetry.WithRecordedReportingAnswer(true))
	}
	for _, testCase := range []struct {
		name           string
		assignmentLine string
		want           Telemetry
	}{
		{name: "false declines", assignmentLine: "IPTV_TELEMETRY=\"false\"\n", want: Telemetry{Consent: TelemetryConsentDeclined, TraceRate: DefaultTraceRate}},
		{name: "true grants the wizard selection", assignmentLine: "IPTV_TELEMETRY=\"true\"\n", want: everyCategory},
		{name: "absent line", assignmentLine: "", want: defaultTelemetry()},
		{name: "other value", assignmentLine: "IPTV_TELEMETRY=\"yes\"\n", want: defaultTelemetry()},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "udm-iptv.conf")
			shellConfiguration := "IPTV_WAN_INTERFACE=eth8\nIPTV_WAN_RANGES=213.75.0.0/16\n" + testCase.assignmentLine
			if err := atomicfile.Write(path, []byte(shellConfiguration), 0o600); err != nil {
				t.Fatal(err)
			}
			value, found, err := ImportFirstLegacy([]string{filepath.Join(t.TempDir(), "absent.conf"), path})
			if err != nil || !found {
				t.Fatalf("found=%t err=%v", found, err)
			}
			if value.Telemetry != testCase.want {
				t.Fatalf("telemetry = %+v, want %+v", value.Telemetry, testCase.want)
			}
			if value.Telemetry.RemoteReportingConsented() != (testCase.want.Consent == TelemetryConsentGranted) {
				t.Fatalf("reporting consented = %t for %+v", value.Telemetry.RemoteReportingConsented(), value.Telemetry)
			}
		})
	}
}

const savedConfigurationPrefix = `{"profile":"custom","wan":{"interface":"eth8","vlan":0,"vlanInterface":"iptv"},"lan":{"interfaces":["br0"]},"proxy":{"program":"improxy","igmpVersion":3},"telemetry":`

func TestSavedTelemetryWithoutConsentRecordLoadsAsOff(t *testing.T) {
	t.Parallel()
	value, err := decodeConfig([]byte(savedConfigurationPrefix + `{"presets":true,"networkIdentity":true,"enabled":true,"errors":true,"logs":true,"metrics":true,"tracing":true,"traceRate":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	if value.Telemetry.Enabled || value.Telemetry.RemoteReportingConsented() {
		t.Fatalf("saved defaults without a consent value enabled reporting: %+v", value.Telemetry)
	}
	declined, err := decodeConfig([]byte(savedConfigurationPrefix + `{"consent":"declined","enabled":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	if declined.Telemetry.Enabled || declined.Telemetry.RemoteReportingConsented() {
		t.Fatalf("declined consent enabled reporting: %+v", declined.Telemetry)
	}
}

func TestRecordedReportingAnswerSurvivesSaveAndLoad(t *testing.T) {
	t.Parallel()
	for _, accepted := range []bool{true, false} {
		value := withPorts(Default())
		value.Telemetry = value.Telemetry.WithRecordedReportingAnswer(accepted)
		path := filepath.Join(t.TempDir(), "config.json")
		if err := Save(path, value); err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if loaded.Telemetry != value.Telemetry || loaded.Telemetry.RemoteReportingConsented() != accepted {
			t.Fatalf("answer %t loaded as %+v", accepted, loaded.Telemetry)
		}
	}
}

func TestDefaultTelemetrySelectsNoRemoteCategory(t *testing.T) {
	t.Parallel()
	data, err := json.Marshal(Default().Telemetry)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "true") {
		t.Fatalf("default telemetry block holds a true value: %s", data)
	}
	granted := Default().Telemetry.WithRecordedReportingAnswer(true)
	everyCategory := Telemetry{Consent: TelemetryConsentGranted, Enabled: true, Errors: true, Logs: true, Metrics: true, Tracing: true, Presets: true, NetworkIdentity: true, TraceRate: DefaultTraceRate}
	if granted != everyCategory {
		t.Fatalf("granted consent left a category off: %+v", granted)
	}
	narrowed := Telemetry{Errors: true, TraceRate: DefaultTraceRate}.WithRecordedReportingAnswer(true)
	if narrowed != (Telemetry{Consent: TelemetryConsentGranted, Enabled: true, Errors: true, TraceRate: DefaultTraceRate}) {
		t.Fatalf("granted consent replaced a saved category choice: %+v", narrowed)
	}
}
