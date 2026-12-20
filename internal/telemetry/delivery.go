package telemetry

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"

	"golang.org/x/sys/unix"

	"github.com/kjanat/udm-iptv/internal/config"
)

var errTelemetryDisabled = errors.New("telemetry disabled in saved configuration")

type deliveryFailureCategory string

const (
	deliveryFailureSettingsUnreadable    deliveryFailureCategory = "settings-unreadable"
	deliveryFailureMinuteBudgetExhausted deliveryFailureCategory = "minute-budget-exhausted"
	deliveryFailureDailyBudgetExhausted  deliveryFailureCategory = "daily-budget-exhausted"
	deliveryFailureStateLocked           deliveryFailureCategory = "state-locked"
	deliveryFailureMalformedData         deliveryFailureCategory = "malformed-data"
	deliveryFailureStateUnavailable      deliveryFailureCategory = "state-unavailable"
	deliveryFailureReportNotQueued       deliveryFailureCategory = "report-not-queued"
	deliveryFailureFlushTimeout          deliveryFailureCategory = "flush-timeout"
	deliveryFailureRequestFailed         deliveryFailureCategory = "request-failed"
	deliveryFailureServerRejected        deliveryFailureCategory = "server-rejected"
	deliveryFailureServerRateLimited     deliveryFailureCategory = "server-rate-limited"
	deliveryFailureBreadcrumbEvicted     deliveryFailureCategory = "breadcrumb-evicted"
	deliveryFailureCounterLimitReached   deliveryFailureCategory = "counter-limit-reached"
)

const maximumDistinctDeliveryFailureCounters = 64

type deliveryFailureCounterKey struct {
	signal   string
	category deliveryFailureCategory
}

var deliveryFailureCounterOverflowKey = deliveryFailureCounterKey{signal: "all", category: deliveryFailureCounterLimitReached}

type deliveryFailureCountForObservationReport struct {
	Signal   string                  `json:"signal"`
	Category deliveryFailureCategory `json:"category"`
	Count    uint64                  `json:"count"`
}

var sentinelErrorsDescribingMalformedTelemetryData = []error{errRateClock, errRateRecord, errStateTooLarge, errInvalidIdentity, io.EOF, io.ErrUnexpectedEOF}

func errorDescribesMalformedTelemetryData(err error) bool {
	for _, sentinel := range sentinelErrorsDescribingMalformedTelemetryData {
		if errors.Is(err, sentinel) {
			return true
		}
	}
	_, syntaxError := errors.AsType[*json.SyntaxError](err)
	_, unmarshalTypeError := errors.AsType[*json.UnmarshalTypeError](err)
	_, marshalerError := errors.AsType[*json.MarshalerError](err)

	return syntaxError || unmarshalTypeError || marshalerError
}

func classifyDeliveryFailureByErrorIdentity(err error) deliveryFailureCategory {
	switch {
	case errors.Is(err, errRateMinute):
		return deliveryFailureMinuteBudgetExhausted
	case errors.Is(err, errRateDay):
		return deliveryFailureDailyBudgetExhausted
	case errors.Is(err, errResearchNotQueued):
		return deliveryFailureReportNotQueued
	case errors.Is(err, errResearchNotFlushed):
		return deliveryFailureFlushTimeout
	case errors.Is(err, unix.EWOULDBLOCK):
		return deliveryFailureStateLocked
	case errorDescribesMalformedTelemetryData(err):
		return deliveryFailureMalformedData
	default:
		return deliveryFailureStateUnavailable
	}
}

func (r *Reporter) countDeliveryFailureClassifiedFromError(signal string, err error) {
	r.countDeliveryFailure(signal, classifyDeliveryFailureByErrorIdentity(err))
}

// countDeliveryFailure counts failures without writing telemetry diagnostics to stderr
// or feeding them back into the pipeline that just failed.
func (r *Reporter) countDeliveryFailure(signal string, category deliveryFailureCategory) {
	if r == nil {
		return
	}
	r.deliveryMu.Lock()
	defer r.deliveryMu.Unlock()
	if r.deliveryFailureCountsBySignalAndCategory == nil {
		r.deliveryFailureCountsBySignalAndCategory = make(map[deliveryFailureCounterKey]uint64)
	}
	key := deliveryFailureCounterKey{signal: signal, category: category}
	if _, counted := r.deliveryFailureCountsBySignalAndCategory[key]; !counted && len(r.deliveryFailureCountsBySignalAndCategory) >= maximumDistinctDeliveryFailureCounters-1 {
		key = deliveryFailureCounterOverflowKey
	}
	r.deliveryFailureCountsBySignalAndCategory[key]++
}

func (r *Reporter) deliveryFailureCountsForObservationReport() []deliveryFailureCountForObservationReport {
	r.deliveryMu.Lock()
	defer r.deliveryMu.Unlock()
	counts := make([]deliveryFailureCountForObservationReport, 0, len(r.deliveryFailureCountsBySignalAndCategory))
	for key, count := range r.deliveryFailureCountsBySignalAndCategory {
		counts = append(counts, deliveryFailureCountForObservationReport{Signal: key.signal, Category: key.category, Count: count})
	}
	slices.SortFunc(counts, func(a, b deliveryFailureCountForObservationReport) int {
		return cmp.Or(cmp.Compare(a.Signal, b.Signal), cmp.Compare(a.Category, b.Category))
	})

	return counts
}

// Flush waits for SDK queues to drain. Success is not a server acknowledgement;
// transport failures are reported separately by deliveryTransport.
func (r *Reporter) Flush() bool {
	if r == nil || r.client == nil {
		return true
	}
	if !r.client.Flush(sentryRequestTimeout) {
		r.countDeliveryFailure("flush", deliveryFailureFlushTimeout)
		return false
	}
	return true
}

type deliveryTransport struct {
	reporter *Reporter
	base     http.RoundTripper
}

func (transport deliveryTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := transport.reporter.deliveryAllowed(); err != nil {
		return nil, err
	}
	response, err := transport.base.RoundTrip(request)
	if err != nil {
		transport.reporter.countDeliveryFailure("transport", deliveryFailureRequestFailed)
		return response, fmt.Errorf("send telemetry request: %w", err)
	}
	if response.StatusCode >= http.StatusBadRequest {
		transport.reporter.countDeliveryFailure("transport", deliveryFailureServerRejected)
	}
	if limits := response.Header.Get("X-Sentry-Rate-Limits"); limits != "" {
		transport.reporter.countDeliveryFailure("transport", deliveryFailureServerRateLimited)
	}
	return response, nil
}

func (r *Reporter) deliveryAllowed() error {
	if r.configPath == "" {
		return nil
	}
	value, err := config.Load(r.configPath)
	if err != nil {
		r.countDeliveryFailure("transport", deliveryFailureSettingsUnreadable)
		return fmt.Errorf("check telemetry delivery settings: %w", err)
	}
	if !reportingEnabled(value.Telemetry) {
		return errTelemetryDisabled
	}
	return nil
}
