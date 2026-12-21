package telemetry

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/attribute"

	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/config/configtest"
)

func TestAddressLiteralsBecomeClassAliases(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name string
		text string
		want string
	}{
		{"private with prefix length", "inet 192.168.1.5/24 brd 192.168.1.255", "inet <private-ip-1>/24 brd <private-ip-2>"},
		{"one alias per address", "10.0.0.1 via 10.0.0.1 and 10.0.0.2", "<private-ip-1> via <private-ip-1> and <private-ip-2>"},
		{"carrier NAT", "100.64.3.9", "<carrier-nat-ip-1>"},
		{"link local", "169.254.7.7", "<link-local-ip-1>"},
		{"multicast group", "joined 239.1.1.1", "joined <multicast-group-1>"},
		{"public", "route 213.75.112.0/21 src 213.75.112.9", "route <public-ip-1>/21 src <public-ip-2>"},
		{"class counters", "10.0.0.1 213.75.112.9 10.0.0.2", "<private-ip-1> <public-ip-1> <private-ip-2>"},
		{"special purpose", "192.0.2.1 198.18.0.1 240.0.0.1 192.0.0.170 192.0.2.1", "<special-purpose-ip-1> <special-purpose-ip-2> <special-purpose-ip-3> <special-purpose-ip-4> <special-purpose-ip-1>"},
		{"globally reachable entries inside special-purpose blocks", "192.0.0.9 192.0.0.10", "<public-ip-1> <public-ip-2>"},
		{"edges of the private and carrier NAT blocks", "172.31.255.255 172.32.0.0 100.127.255.255 100.128.0.0", "<private-ip-1> <public-ip-1> <carrier-nat-ip-1> <public-ip-2>"},
		{"unspecified, loopback and netmask", "0.0.0.0/0 127.0.0.1 255.255.240.0 255.255.255.255", "0.0.0.0/0 127.0.0.1 255.255.240.0 255.255.255.255"},
		{"leading zeros", "192.168.001.005 192.168.1.5", "<private-ip-1> <private-ip-1>"},
		{"port", "10.0.0.1:53", "<private-ip-1>:53"},
		{"end of sentence", "bound to 10.0.0.1.", "bound to <private-ip-1>."},
		{"range", "10.0.0.10-10.0.0.20", "<private-ip-1>-<private-ip-2>"},
		{"IPv6 with zone and prefix length", "fe80::1%iptv 2001:db8::5/64 FE80::1", "<ipv6-address-1>%iptv <ipv6-address-2>/64 <ipv6-address-1>"},
		{"IPv6 unspecified and loopback", ":: ::1/128", ":: ::1/128"},
		{"IPv4 in IPv6", "::ffff:192.168.1.5", "<ipv6-address-1>"},
		{"bracketed IPv6 with port", "[2001:db8::5]:443", "[<ipv6-address-1>]:443"},
		{"full IPv6 after a hex label", "src:2001:db8:0:0:0:0:0:1", "src:<ipv6-address-1>"},
		{"hardware address forms", "aa:bb:cc:dd:ee:ff AA-BB-CC-DD-EE-FF aabb.ccdd.eeff 00:11:22:33:44:55", "<mac-1> <mac-1> <mac-1> <mac-2>"},
		{"EUI-64", "00:11:22:33:44:55:66:77", "<mac-1>"},
		{"labels before a colon", "src:10.0.0.1 mac:aa:bb:cc:dd:ee:ff id:aa-bb-cc-dd-ee-ff addr:fe80::1", "src:<private-ip-1> mac:<mac-1> id:<mac-1> addr:<ipv6-address-1>"},
		{"dotted versions", "firmware 4.0.6.31.2 kernel 5.15.0 release 5.0.0-preview.5", "firmware 4.0.6.31.2 kernel 5.15.0 release 5.0.0-preview.5"},
		{"octet above 255 or in hex", "300.1.1.1 1.2.3.999 1.2.3.4444 ab.cd.ef.12", "300.1.1.1 1.2.3.999 1.2.3.4444 ab.cd.ef.12"},
		{"times and identifiers", "2026-12-11T17:50:13.123456Z 12:34:56 550e8400-e29b-41d4-a716-446655440000 9a3a45d01531a20e89ac6ae10b0b0beb eth8.4", "2026-12-11T17:50:13.123456Z 12:34:56 550e8400-e29b-41d4-a716-446655440000 9a3a45d01531a20e89ac6ae10b0b0beb eth8.4"},
		{"separator lines", "---- .... :::: -a- .b.", "---- .... :::: -a- .b."},
		{"binary bytes", "\x80\xff 10.0.0.1 \x00", "\x80\xff <private-ip-1> \x00"},
		{"empty", "", ""},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			if got := newReportAddressAliases().redactString(testCase.text); got != testCase.want {
				t.Fatalf("redacted %q to %q, want %q", testCase.text, got, testCase.want)
			}
		})
	}
}

const (
	leasedAddress      = "10.207.79.141"
	leaseRouter        = "10.207.79.1"
	receiverAddress    = "192.168.10.152"
	providerSource     = "213.75.112.9"
	channelGroup       = "239.1.1.1"
	uplinkIPv6         = "2001:db8:42::7"
	receiverHardwareID = "aa:bb:cc:dd:ee:ff"
)

var (
	addressLiteralsInFailure = []string{leasedAddress, leaseRouter, receiverAddress, providerSource, channelGroup, uplinkIPv6, receiverHardwareID}
	errLeaseWithAddresses    = errors.New("lease " + leasedAddress + "/20 via " + leaseRouter + " for " + receiverHardwareID + " expired")
)

func assertNoAddressLiteral(t *testing.T, subject, text string) {
	t.Helper()
	for _, literal := range addressLiteralsInFailure {
		if strings.Contains(text, literal) {
			t.Fatalf("%s carries %s: %s", subject, literal, text)
		}
	}
}

func attachmentText(t *testing.T, event *sentry.Event, filename string) string {
	t.Helper()
	for _, attachment := range event.Attachments {
		if attachment.Filename == filename {
			return string(attachment.Payload)
		}
	}
	t.Fatalf("event has no attachment %s", filename)

	return ""
}

func failAnOperationWithAddressesEverywhere(t *testing.T, diagnostics []byte) (*sentry.Event, []*sentry.Event) {
	t.Helper()
	r, transport := newRecordingReporter(t, testSettings())
	r.hub.AddBreadcrumb(&sentry.Breadcrumb{
		Category: "dhcp", Message: "offer from " + leaseRouter,
		Data: map[string]any{"receiver": receiverHardwareID, "attempt": 2},
	}, nil)
	if _, err := io.WriteString(r.LineWriter(t.Context(), "proxy"), "join "+channelGroup+" from "+receiverAddress+" ("+receiverHardwareID+")\nsource "+providerSource+" on "+uplinkIPv6+"\n"); err != nil {
		t.Fatal(err)
	}
	r.Warn(t.Context(), "udhcpc: lease of "+leasedAddress+" obtained from "+leaseRouter)
	err := r.Run(t.Context(), "service.health", func(ctx context.Context) error {
		Attach(ctx, diagnostics)

		return errLeaseWithAddresses
	})
	if !errors.Is(err, errLeaseWithAddresses) || err.Error() != "lease 10.207.79.141/20 via 10.207.79.1 for aa:bb:cc:dd:ee:ff expired" {
		t.Fatalf("local error = %v", err)
	}
	r.Close()
	failures := failureEvents(transport.events)
	assertEqual(t, "failures", len(failures), 1)

	return failures[0], transport.events
}

func TestFailureReportCarriesAliasesOnTheWire(t *testing.T) {
	diagnostics := []byte("Addresses: " + leasedAddress + "/20\nRouter: " + leaseRouter + "\nReceiver: " + receiverAddress + " " + receiverHardwareID + "\nUplink: " + uplinkIPv6 + "/64\n")
	local := bytes.Clone(diagnostics)
	failure, events := failAnOperationWithAddressesEverywhere(t, diagnostics)
	if !bytes.Equal(diagnostics, local) {
		t.Fatalf("local diagnostics = %q", diagnostics)
	}
	assertEqual(t, "exception value", failure.Exception[0].Value, "lease <private-ip-1>/20 via <private-ip-2> for <mac-1> expired")
	var offer *sentry.Breadcrumb
	for _, breadcrumb := range failure.Breadcrumbs {
		assertNoAddressLiteral(t, "breadcrumb", breadcrumb.Message)
		if breadcrumb.Category == "dhcp" {
			offer = breadcrumb
		}
	}
	if offer == nil || offer.Message != "offer from <private-ip-2>" || offer.Data["receiver"] != "<mac-1>" || offer.Data["attempt"] != 2 {
		t.Fatalf("offer breadcrumb = %+v", offer)
	}
	assertEqual(t, "diagnostics attachment", attachmentText(t, failure, attachmentName),
		"Addresses: <private-ip-1>/20\nRouter: <private-ip-2>\nReceiver: <private-ip-3> <mac-1>\nUplink: <ipv6-address-1>/64\n")
	assertEqual(t, "subprocess output attachment", attachmentText(t, failure, "udm-iptv-proxy-tail.log"),
		"join <multicast-group-1> from <private-ip-3> (<mac-1>)\nsource <public-ip-1> on <ipv6-address-1>\n")
	assertEqual(t, "warning log lines", strings.Join(warningLogLines(t, events), "\n"), "udhcpc: lease of <private-ip-1> obtained from <private-ip-2>")
}

func warningLogLines(t *testing.T, events []*sentry.Event) []string {
	t.Helper()
	var warnings []string
	for _, event := range events {
		for _, log := range event.Logs {
			assertNoAddressLiteral(t, "log line", log.Body)
			if log.Level == sentry.LogLevelWarn {
				warnings = append(warnings, log.Body)
			}
		}
	}

	return warnings
}

func TestScopeBreadcrumbsAreRedactedPerReport(t *testing.T) {
	r, transport := newRecordingReporter(t, testSettings())
	r.breadcrumb("offer from "+leaseRouter, sentry.LevelInfo)
	r.failure(t.Context(), "install", errLeaseWithAddresses, false)
	r.failure(t.Context(), "install", errOperationFailed, false)
	r.Close()
	failures := failureEvents(transport.events)
	assertEqual(t, "failures", len(failures), 2)
	assertEqual(t, "breadcrumb beside the lease error", failures[0].Breadcrumbs[0].Message, "offer from <private-ip-2>")
	assertEqual(t, "breadcrumb beside the plain error", failures[1].Breadcrumbs[0].Message, "offer from <private-ip-1>")
}

func TestLargeDiagnosticsAreRedactedBeforeCompression(t *testing.T) {
	line := "route " + providerSource + " via " + leaseRouter + " dev iptv lladdr " + receiverHardwareID + "\n"
	failure, _ := failAnOperationWithAddressesEverywhere(t, []byte(strings.Repeat(line, 2*attachmentCompressionThreshold/len(line))))
	reader, err := gzip.NewReader(strings.NewReader(attachmentText(t, failure, attachmentName+".gz")))
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	assertNoAddressLiteral(t, "compressed diagnostics", string(decoded))
	if !strings.HasPrefix(string(decoded), "route <public-ip-1> via <private-ip-2> dev iptv lladdr <mac-1>\nroute <public-ip-1> via <private-ip-2> dev iptv lladdr <mac-1>\n") {
		t.Fatalf("compressed diagnostics start with %q", decoded[:160])
	}
}

func TestLogAttributesAreRedactedBesideTheBody(t *testing.T) {
	r, _ := newRecordingReporter(t, testSettings())
	defer r.Close()
	log := r.filterLog(&sentry.Log{Body: "lease of " + leasedAddress, Attributes: map[string]attribute.Value{
		"router":    attribute.StringValue(leaseRouter),
		"address":   attribute.StringValue(leasedAddress),
		"receivers": attribute.StringSliceValue([]string{receiverAddress, receiverHardwareID}),
		"attempt":   attribute.Int64Value(2),
	}})
	if log == nil {
		t.Fatal("log dropped")
	}
	assertEqual(t, "body", log.Body, "lease of <private-ip-1>")
	assertAttribute(t, "log", log.Attributes, "address", "<private-ip-1>")
	assertAttribute(t, "log", log.Attributes, "router", "<private-ip-3>")
	if receivers := log.Attributes["receivers"].AsStringSlice(); len(receivers) != 2 || receivers[0] != "<private-ip-2>" || receivers[1] != "<mac-1>" {
		t.Fatalf("receivers = %q", receivers)
	}
	assertEqual(t, "attempt", log.Attributes["attempt"].AsInt64(), 2)
	assertAttribute(t, "log", log.Attributes, "sentry.release", r.release)
}

func TestTraceSpansAreRedacted(t *testing.T) {
	r, transport := newRecordingReporter(t, testSettings())
	_ = r.Run(t.Context(), "install", func(ctx context.Context) error {
		child := sentry.SpanFromContext(ctx).StartChild(stepOp, sentry.WithDescription("probe "+leaseRouter))
		child.SetData("receiver", receiverHardwareID)
		child.SetData("attempt", 2)
		child.Finish()

		return nil
	})
	r.Close()
	for _, event := range transport.events {
		if event.Type != "transaction" {
			continue
		}
		assertEqual(t, "spans", len(event.Spans), 1)
		span := event.Spans[0]
		if span.Description != "probe <private-ip-1>" || span.Data["receiver"] != "<mac-1>" || span.Data["attempt"] != 2 {
			t.Fatalf("span = %q %+v", span.Description, span.Data)
		}

		return
	}
	t.Fatal("transaction missing")
}

func TestConfigurationReportSendsTheDocumentedSettingsAsIs(t *testing.T) {
	r, transport := researchReporter(t)
	value := configtest.Custom()
	value.WAN.VLANMAC = receiverHardwareID
	value.WAN.DHCP = false
	value.WAN.StaticAddress = leasedAddress + "/20"
	value.WAN.NATDestinations = append(value.WAN.NATDestinations, "213.75.112.0/21")
	if err := r.RecordConfiguration(t.Context(), value, true, nil); err != nil {
		t.Fatal(err)
	}
	report := reportAt(t, transport, 0)
	assertEqual(t, "VLAN hardware address", report.Settings.WAN.VLANMAC, receiverHardwareID)
	assertEqual(t, "static address", report.Settings.WAN.StaticAddress, leasedAddress+"/20")
	if !strings.Contains(strings.Join(report.Settings.WAN.NATDestinations, " "), "213.75.112.0/21") {
		t.Fatalf("NAT destinations = %q", report.Settings.WAN.NATDestinations)
	}
}

func TestNetworkIdentityLookupErrorCarriesAliasesBesideTheDocumentedIdentity(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name        string
		lookupError string
		want        string
	}{
		{"resolver and public address in the lookup error", "lookup 11.22.33.44 on 192.168.1.1:53 timed out", "lookup <public-ip-1> on <private-ip-1>:53 timed out"},
		{"lookup error without an address", "request public IP: context deadline exceeded after 3000 ms", "request public IP: context deadline exceeded after 3000 ms"},
		{"no lookup error", "", ""},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			r, transport := researchReporter(t)
			identity := NetworkIdentity{IP: "11.22.33.44", IPSource: ipSourceWAN, PTR: "customer.kpn.net.", LookupError: testCase.lookupError}
			if err := r.RecordConfiguration(t.Context(), configtest.Custom(), true, func(context.Context) NetworkIdentity { return identity }); err != nil {
				t.Fatal(err)
			}
			report := reportAt(t, transport, 0)
			if report.Network == nil || report.Network.IP != "11.22.33.44" || report.Network.PTR != "customer.kpn.net." {
				t.Fatalf("network identity = %+v", report.Network)
			}
			assertEqual(t, "lookup error", report.Network.LookupError, testCase.want)
		})
	}
}

func TestObservationSnapshotIsRedacted(t *testing.T) {
	r, transport := researchReporter(t)
	snapshot := `{"network":{"target":"iptv","addresses":["` + leasedAddress + `/20"]},"lease":{"address":"` + leasedAddress + `","mask":"255.255.240.0","router":"` + leaseRouter + `"},"neighbours":["` + receiverHardwareID + `"]}`
	if err := r.RecordObservation(t.Context(), Observation{Snapshot: json.RawMessage(snapshot)}); err != nil {
		t.Fatal(err)
	}
	report := reportAt(t, transport, 0)
	if report.Observation == nil {
		t.Fatal("observation missing")
	}
	var got, want any
	if err := json.Unmarshal(report.Observation.Snapshot, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"network":{"target":"iptv","addresses":["<private-ip-1>/20"]},"lease":{"address":"<private-ip-1>","mask":"255.255.240.0","router":"<private-ip-2>"},"neighbours":["<mac-1>"]}`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot = %s", report.Observation.Snapshot)
	}
	if err := r.RecordObservation(t.Context(), Observation{Active: true}); err != nil {
		t.Fatal(err)
	}
	if healthy := reportAt(t, transport, 1); healthy.Observation == nil || healthy.Observation.Snapshot != nil {
		t.Fatalf("healthy observation = %+v", healthy.Observation)
	}
}

func TestNATDestinationMetricKeepsOnlyTheCatalogPrefixesOfTheSelectedProfile(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name            string
		selectedProfile string
		metricName      string
		destination     string
		want            string
	}{
		{"public catalog prefix of the selected profile", "kpn", MetricNATDestinationPackets, "213.75.0.0/16", "213.75.0.0/16"},
		{"private catalog prefix of the selected profile", "solcon", MetricNATDestinationPackets, "10.0.0.0/8", "10.0.0.0/8"},
		{"prefix inside a catalog prefix of the selected profile", "kpn", MetricNATDestinationPackets, "213.75.112.0/21", "<public-ip-1>/21"},
		{"catalog prefix of another profile", "magentatv", MetricNATDestinationPackets, "213.75.0.0/16", "<public-ip-1>/16"},
		{"custom profile", config.ProfileCustom, MetricNATDestinationPackets, "213.75.0.0/16", "<public-ip-1>/16"},
		{"no selected profile", "", MetricNATDestinationPackets, "10.0.0.0/8", "<private-ip-1>/8"},
		{"destination that is not a prefix", "kpn", MetricNATDestinationPackets, "eth8 " + leaseRouter, "eth8 <private-ip-1>"},
		{"catalog prefix in another metric", "kpn", "other.metric", "213.75.0.0/16", "<public-ip-1>/16"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			r, _ := newRecordingReporter(t, testSettings())
			defer r.Close()
			r.SetMetadata("UDMPRO", "5.1.31", "", "", "improxy", testCase.selectedProfile)
			metric := r.filterMetric(&sentry.Metric{Name: testCase.metricName, Attributes: map[string]attribute.Value{
				MetricAttributeNATDestination: attribute.StringValue(testCase.destination),
				"attempt":                     attribute.Int64Value(2),
			}})
			if metric == nil {
				t.Fatal("metric dropped")
			}
			assertAttribute(t, "metric", metric.Attributes, MetricAttributeNATDestination, testCase.want)
			assertEqual(t, "attempt", metric.Attributes["attempt"].AsInt64(), 2)
			assertAttribute(t, "metric", metric.Attributes, "sentry.release", r.release)
		})
	}
}

func TestNATDestinationMetricWithoutADestinationGainsNone(t *testing.T) {
	r, _ := newRecordingReporter(t, testSettings())
	defer r.Close()
	r.SetMetadata("UDMPRO", "5.1.31", "", "", "improxy", "kpn")
	metric := r.filterMetric(&sentry.Metric{Name: MetricNATDestinationPackets})
	if metric == nil {
		t.Fatal("metric dropped")
	}
	if destination, present := metric.Attributes[MetricAttributeNATDestination]; present {
		t.Fatalf("destination = %v", destination.AsInterface())
	}
	assertAttribute(t, "metric", metric.Attributes, "sentry.release", r.release)
}

func TestMetricStringAttributesCarryAliases(t *testing.T) {
	r, _ := newRecordingReporter(t, testSettings())
	defer r.Close()
	metric := r.filterMetric(&sentry.Metric{Name: "operation.completed", Attributes: map[string]attribute.Value{
		"operation": attribute.StringValue("probe " + leaseRouter),
		"receivers": attribute.StringSliceValue([]string{receiverAddress, receiverHardwareID}),
	}})
	if metric == nil {
		t.Fatal("metric dropped")
	}
	assertAttribute(t, "metric", metric.Attributes, "operation", "probe <private-ip-1>")
	if receivers := metric.Attributes["receivers"].AsStringSlice(); len(receivers) != 2 || receivers[0] != "<private-ip-2>" || receivers[1] != "<mac-1>" {
		t.Fatalf("receivers = %q", receivers)
	}
}

func TestCutTextReplacesALeadingAddressFragmentAndKeepsADate(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name string
		text string
		want string
	}{
		{"IPv4 fragment", "168.1.15 joined", "<address-fragment> joined"},
		{"MAC fragment", "bb:cc:dd:ee:ff joined", "<address-fragment> joined"},
		{"IPv6 fragment", "7:aabb:ccff:fedd:eeff joined", "<address-fragment> joined"},
		{"fragment before whole addresses", "168.1.15 via 10.0.0.1", "<address-fragment> via 10.0.0.1"},
		{"whole leading address", "192.168.1.15 joined", "192.168.1.15 joined"},
		{"RFC 3339 timestamp", "2026-12-20T01:02:03Z joined", "2026-12-20T01:02:03Z joined"},
		{"journal short-iso timestamp", "2026-12-20T01:02:03.123456+0100 joined", "2026-12-20T01:02:03.123456+0100 joined"},
		{"date and time", "2026-12-20 01:02:03 joined", "2026-12-20 01:02:03 joined"},
		{"leading run with one separator", "1.15 joined", "1.15 joined"},
		{"leading text", "joined 192.168.1.15", "joined 192.168.1.15"},
		{"empty", "", ""},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			if got := string(withALeadingAddressFragmentReplaced([]byte(testCase.text))); got != testCase.want {
				t.Fatalf("replaced %q with %q, want %q", testCase.text, got, testCase.want)
			}
		})
	}
}

func TestFailureAttachmentStartingWithATimestampKeepsIt(t *testing.T) {
	failure, _ := failAnOperationWithAddressesEverywhere(t, []byte("2026-12-20T01:02:03Z joined\nReceiver: "+receiverAddress+"\n"))
	assertEqual(t, "diagnostics attachment", attachmentText(t, failure, attachmentName), "2026-12-20T01:02:03Z joined\nReceiver: <private-ip-3>\n")
}
