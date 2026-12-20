package telemetry

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

type transportFailingWithDistinctAddressInEveryMessage struct{ attempts *int }

func (transport transportFailingWithDistinctAddressInEveryMessage) RoundTrip(*http.Request) (*http.Response, error) {
	*transport.attempts++

	address := &net.TCPAddr{IP: net.ParseIP(fmt.Sprintf("192.0.2.%d", *transport.attempts)), Port: 40000 + *transport.attempts}

	return nil, &net.OpError{Op: "dial", Net: "tcp", Addr: address, Err: unix.ECONNREFUSED}
}

func sendFailingTelemetryRequests(t *testing.T, r *Reporter, requests int) {
	t.Helper()
	attempts := 0
	transport := deliveryTransport{reporter: r, base: transportFailingWithDistinctAddressInEveryMessage{attempts: &attempts}}
	for range requests {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.invalid/envelope", nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := transport.RoundTrip(request)
		if response != nil {
			_ = response.Body.Close()
		}
		if err == nil {
			t.Fatal("failing transport reported success")
		}
	}
}

func rawObservationReportPayload(t *testing.T, transport *recordingTransport) string {
	t.Helper()
	for _, event := range transport.events {
		for _, log := range event.Logs {
			if log.Body != "installation observation" {
				continue
			}
			text, _ := log.Attributes["research.report"].AsInterface().(string)

			return text
		}
	}
	t.Fatal("no observation report sent")

	return ""
}

func TestTransportErrorsWithDistinctMessagesShareOneDeliveryFailureCounter(t *testing.T) {
	r := &Reporter{}
	sendFailingTelemetryRequests(t, r, 50)
	if len(r.deliveryFailureCountsBySignalAndCategory) != 1 {
		t.Fatalf("50 transport messages with different addresses created %d counters: %v", len(r.deliveryFailureCountsBySignalAndCategory), r.deliveryFailureCountsBySignalAndCategory)
	}
}

func TestObservationReportCarriesDeliveryFailureCountsWithoutAddresses(t *testing.T) {
	r, transport := researchReporter(t)
	sendFailingTelemetryRequests(t, r, 3)
	if err := r.RecordObservation(t.Context(), Observation{Active: true}); err != nil {
		t.Fatal(err)
	}
	payload := rawObservationReportPayload(t, transport)
	if strings.Contains(payload, "192.0.2.") {
		t.Fatalf("observation report leaked a transport address: %s", payload)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &fields); err != nil {
		t.Fatal(err)
	}
	var counts []map[string]any
	if err := json.Unmarshal(fields["delivery_failures_since_process_start"], &counts); err != nil {
		t.Fatalf("observation report lacks delivery failure counts: %s: %v", payload, err)
	}
	want := []map[string]any{{"signal": "transport", "category": "request-failed", "count": float64(3)}}
	if fmt.Sprint(counts) != fmt.Sprint(want) {
		t.Fatalf("delivery failure counts = %v, want %v", counts, want)
	}
}

func TestObservationReportOmitsDeliveryFailuresWhenNoneOccurred(t *testing.T) {
	r, transport := researchReporter(t)
	if err := r.RecordObservation(t.Context(), Observation{Active: true}); err != nil {
		t.Fatal(err)
	}
	if payload := rawObservationReportPayload(t, transport); strings.Contains(payload, "delivery_failures_since_process_start") {
		t.Fatalf("observation without delivery failures carries counts: %s", payload)
	}
}

func TestDeliveryFailureCountsForObservationReportAreSortedBySignalThenCategory(t *testing.T) {
	r := &Reporter{}
	r.countDeliveryFailure("transport", deliveryFailureServerRejected)
	r.countDeliveryFailure("logs", deliveryFailureMinuteBudgetExhausted)
	r.countDeliveryFailure("transport", deliveryFailureRequestFailed)
	r.countDeliveryFailure("transport", deliveryFailureRequestFailed)
	got := r.deliveryFailureCountsForObservationReport()
	want := []deliveryFailureCountForObservationReport{
		{Signal: "logs", Category: deliveryFailureMinuteBudgetExhausted, Count: 1},
		{Signal: "transport", Category: deliveryFailureRequestFailed, Count: 2},
		{Signal: "transport", Category: deliveryFailureServerRejected, Count: 1},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("report counts = %v, want %v", got, want)
	}
}

func TestDeliveryFailureCountersStopGrowingAtTheirLimit(t *testing.T) {
	r := &Reporter{}
	const signals = 200
	for index := range signals {
		r.countDeliveryFailure(fmt.Sprintf("signal-%d", index), deliveryFailureRequestFailed)
	}
	r.countDeliveryFailure("signal-0", deliveryFailureRequestFailed)
	counts := r.deliveryFailureCountsBySignalAndCategory
	if len(counts) != maximumDistinctDeliveryFailureCounters {
		t.Fatalf("%d different signals created %d counters, want %d", signals, len(counts), maximumDistinctDeliveryFailureCounters)
	}
	if got := counts[deliveryFailureCounterKey{signal: "signal-0", category: deliveryFailureRequestFailed}]; got != 2 {
		t.Fatalf("counter created before the limit = %d, want 2", got)
	}
	if got, want := counts[deliveryFailureCounterOverflowKey], uint64(signals-(maximumDistinctDeliveryFailureCounters-1)); got != want {
		t.Fatalf("overflow counter = %d, want %d", got, want)
	}
}

func TestNilReporterIgnoresDeliveryFailures(_ *testing.T) {
	var r *Reporter
	r.countDeliveryFailure("transport", deliveryFailureRequestFailed)
}

type acceptedDeliveryWithServerRateLimits struct{}

func (acceptedDeliveryWithServerRateLimits) RoundTrip(*http.Request) (*http.Response, error) {
	header := make(http.Header)
	header.Set("X-Sentry-Rate-Limits", "60:error:organization")

	return &http.Response{StatusCode: http.StatusOK, Header: header, Body: http.NoBody}, nil
}

func TestServerRateLimitsAreCountedAsOneCategory(t *testing.T) {
	r := &Reporter{}
	transport := deliveryTransport{reporter: r, base: acceptedDeliveryWithServerRateLimits{}}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.invalid/envelope", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	want := map[deliveryFailureCounterKey]uint64{{signal: "transport", category: deliveryFailureServerRateLimited}: 1}
	if !maps.Equal(r.deliveryFailureCountsBySignalAndCategory, want) {
		t.Fatalf("counts = %v, want %v", r.deliveryFailureCountsBySignalAndCategory, want)
	}
}

func TestUnreadableSettingsBeforeDeliveryAreCountedAsOneCategory(t *testing.T) {
	r := &Reporter{configPath: filepath.Join(t.TempDir(), "missing", "config.json")}
	transport := deliveryTransport{reporter: r, base: rejectedDelivery{}}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.invalid/envelope", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := transport.RoundTrip(request)
	if response != nil {
		_ = response.Body.Close()
	}
	if err == nil {
		t.Fatal("delivery proceeded without readable settings")
	}
	want := map[deliveryFailureCounterKey]uint64{{signal: "transport", category: deliveryFailureSettingsUnreadable}: 1}
	if !maps.Equal(r.deliveryFailureCountsBySignalAndCategory, want) {
		t.Fatalf("counts = %v, want %v", r.deliveryFailureCountsBySignalAndCategory, want)
	}
}

func jsonErrorFromDecoding(t *testing.T, data string, target any) error {
	t.Helper()
	err := json.Unmarshal([]byte(data), target)
	if err == nil {
		t.Fatalf("decoding %q succeeded", data)
	}

	return fmt.Errorf("decode %q: %w", data, err)
}

func TestDeliveryFailureClassificationByErrorIdentity(t *testing.T) {
	_, marshalerError := json.Marshal(json.RawMessage("not JSON"))
	if marshalerError == nil {
		t.Fatal("encoding an invalid raw message succeeded")
	}
	for _, test := range []struct {
		name string
		err  error
		want deliveryFailureCategory
	}{
		{"minute budget", fmt.Errorf("allow logs: %w", errRateMinute), deliveryFailureMinuteBudgetExhausted},
		{"daily budget", fmt.Errorf("allow logs: %w", errRateDay), deliveryFailureDailyBudgetExhausted},
		{"report not queued", fmt.Errorf("queue configuration: %w", errResearchNotQueued), deliveryFailureReportNotQueued},
		{"report not flushed", errResearchNotFlushed, deliveryFailureFlushTimeout},
		{"state locked", fmt.Errorf("lock telemetry state: %w", unix.EWOULDBLOCK), deliveryFailureStateLocked},
		{"budget clock", errRateClock, deliveryFailureMalformedData},
		{"negative budget counters", errRateRecord, deliveryFailureMalformedData},
		{"state too large", errStateTooLarge, deliveryFailureMalformedData},
		{"invalid identity", errInvalidIdentity, deliveryFailureMalformedData},
		{"empty state", io.EOF, deliveryFailureMalformedData},
		{"truncated state", fmt.Errorf("read telemetry budget: %w", io.ErrUnexpectedEOF), deliveryFailureMalformedData},
		{"syntax", fmt.Errorf("parse telemetry state: %w", jsonErrorFromDecoding(t, "{", &researchState{})), deliveryFailureMalformedData},
		{"field type", fmt.Errorf("parse telemetry state: %w", jsonErrorFromDecoding(t, `{"id":1}`, &researchState{})), deliveryFailureMalformedData},
		{"encoding", fmt.Errorf("encode observation report: %w", marshalerError), deliveryFailureMalformedData},
		{"file access", fmt.Errorf("open telemetry state: %w", &fs.PathError{Op: "open", Path: "/run/udm-iptv/telemetry-research.json", Err: unix.EACCES}), deliveryFailureStateUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := classifyDeliveryFailureByErrorIdentity(test.err); got != test.want {
				t.Fatalf("classify(%v) = %q, want %q", test.err, got, test.want)
			}
		})
	}
}
