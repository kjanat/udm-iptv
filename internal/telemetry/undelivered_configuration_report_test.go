package telemetry

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config/configtest"
)

func exhaustPresetsBudget(r *Reporter) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.window = time.Now()
	r.counts["presets"] = presetsPerMinute
}

func restorePresetsBudget(r *Reporter) {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.counts)
}

func researchReportKinds(transport *recordingTransport) []string {
	kinds := []string{}
	for _, event := range transport.events {
		for _, log := range event.Logs {
			if researchLog(log.Body) {
				kinds = append(kinds, strings.TrimPrefix(log.Body, "installation "))
			}
		}
	}

	return kinds
}

func loadResearchStateOfReporter(t *testing.T, r *Reporter) researchState {
	t.Helper()
	state, err := loadResearchState(filepath.Join(r.stateDir, "telemetry-research.json"))
	if err != nil {
		t.Fatal(err)
	}

	return state
}

func assertFirstSaveArrived(t *testing.T, report researchReport) {
	t.Helper()
	assertEqual(t, "report kind", report.Kind, "configuration")
	assertEqual(t, "revision", report.Revision, uint64(1))
	assertEqual(t, "previous revision", report.PreviousRevision, uint64(0))
	if len(report.ChangedFields) == 0 || report.Settings == nil {
		t.Fatalf("undelivered change lost: changed fields %v, settings %v", report.ChangedFields, report.Settings)
	}
}

func TestRateLimitedConfigurationChangeArrivesWithTheNextSaveOfTheSameConfiguration(t *testing.T) {
	r, transport := researchReporter(t)
	value := configtest.Custom()
	exhaustPresetsBudget(r)
	if err := r.RecordConfiguration(t.Context(), value, true, nil); !errors.Is(err, errResearchNotQueued) {
		t.Fatalf("rate-limited configuration report returned %v, want %v", err, errResearchNotQueued)
	}
	restorePresetsBudget(r)
	if err := r.RecordConfiguration(t.Context(), value, true, nil); err != nil {
		t.Fatal(err)
	}
	assertFirstSaveArrived(t, reportAt(t, transport, 0))
	if state := loadResearchStateOfReporter(t, r); state.UndeliveredConfigurationReport != nil {
		t.Fatalf("delivered change still undelivered: %+v", state.UndeliveredConfigurationReport)
	}
}

func TestRateLimitedConfigurationChangeArrivesBeforeTheNextObservation(t *testing.T) {
	r, transport := researchReporter(t)
	exhaustPresetsBudget(r)
	if err := r.RecordConfiguration(t.Context(), configtest.Custom(), false, nil); !errors.Is(err, errResearchNotQueued) {
		t.Fatalf("rate-limited configuration report returned %v, want %v", err, errResearchNotQueued)
	}
	restorePresetsBudget(r)
	if err := r.RecordObservation(t.Context(), Observation{Active: true}); err != nil {
		t.Fatal(err)
	}
	if kinds := researchReportKinds(transport); !reflect.DeepEqual(kinds, []string{"configuration", "observation"}) {
		t.Fatalf("research reports %v, want the configuration retry before the observation", kinds)
	}
	assertFirstSaveArrived(t, reportAt(t, transport, 0))
	assertEqual(t, "retried applied flag", reportAt(t, transport, 0).Applied, false)
	if state := loadResearchStateOfReporter(t, r); state.UndeliveredConfigurationReport != nil {
		t.Fatalf("delivered change still undelivered: %+v", state.UndeliveredConfigurationReport)
	}
}

func TestFailedConfigurationRetryDuringObservationIsCountedAndStaysUndelivered(t *testing.T) {
	r, transport := researchReporter(t)
	exhaustPresetsBudget(r)
	if err := r.RecordConfiguration(t.Context(), configtest.Custom(), true, nil); !errors.Is(err, errResearchNotQueued) {
		t.Fatalf("rate-limited configuration report returned %v, want %v", err, errResearchNotQueued)
	}
	if err := r.RecordObservation(t.Context(), Observation{Active: true}); !errors.Is(err, errResearchNotQueued) {
		t.Fatalf("rate-limited observation returned %v, want %v", err, errResearchNotQueued)
	}
	if len(transport.events) != 0 {
		t.Fatalf("rate-limited reports sent %d events", len(transport.events))
	}
	if r.deliveryFailureCountsBySignalAndCategory[deliveryFailureCounterKey{signal: "presets", category: deliveryFailureReportNotQueued}] != 1 {
		t.Fatalf("failed retry was not counted: %v", r.deliveryFailureCountsBySignalAndCategory)
	}
	undelivered := loadResearchStateOfReporter(t, r).UndeliveredConfigurationReport
	if undelivered == nil || undelivered.PreviousRevision != 0 || len(undelivered.ChangedFields) == 0 || !undelivered.Applied {
		t.Fatalf("failed retry lost the undelivered change: %+v", undelivered)
	}
}

func TestFlushTimeoutLeavesTheConfigurationChangeForTheDaemonObservation(t *testing.T) {
	timedOut, err := newTestReporter(testSettings(), &refusingFlushTransport{})
	if err != nil {
		t.Fatal(err)
	}
	timedOut.stateDir = t.TempDir()
	defer timedOut.Close()
	if err := timedOut.RecordConfiguration(t.Context(), configtest.Custom(), true, nil); !errors.Is(err, errResearchNotFlushed) {
		t.Fatalf("unflushed configuration report returned %v, want %v", err, errResearchNotFlushed)
	}
	if loadResearchStateOfReporter(t, timedOut).UndeliveredConfigurationReport == nil {
		t.Fatal("unflushed configuration report was marked delivered")
	}
	daemon, transport := researchReporter(t)
	daemon.stateDir = timedOut.stateDir
	if err := daemon.RecordObservation(t.Context(), Observation{Active: true}); err != nil {
		t.Fatal(err)
	}
	assertFirstSaveArrived(t, reportAt(t, transport, 0))
	assertEqual(t, "retried applied flag", reportAt(t, transport, 0).Applied, true)
	if state := loadResearchStateOfReporter(t, daemon); state.UndeliveredConfigurationReport != nil {
		t.Fatalf("delivered change still undelivered: %+v", state.UndeliveredConfigurationReport)
	}
}

func TestDeliveredConfigurationReportIsNotSentAgain(t *testing.T) {
	r, transport := researchReporter(t)
	if err := r.RecordConfiguration(t.Context(), configtest.Custom(), true, nil); err != nil {
		t.Fatal(err)
	}
	if state := loadResearchStateOfReporter(t, r); state.UndeliveredConfigurationReport != nil {
		t.Fatalf("delivered change still undelivered: %+v", state.UndeliveredConfigurationReport)
	}
	if err := r.RecordObservation(t.Context(), Observation{Active: true}); err != nil {
		t.Fatal(err)
	}
	if kinds := researchReportKinds(transport); !reflect.DeepEqual(kinds, []string{"configuration", "observation"}) {
		t.Fatalf("research reports %v, want one configuration and one observation", kinds)
	}
}

func saveTogglingProxyFieldsWhileRateLimited(t *testing.T, r *Reporter) []string {
	t.Helper()
	value := configtest.Custom()
	if err := r.RecordConfiguration(t.Context(), value, true, nil); err != nil {
		t.Fatal(err)
	}
	exhaustPresetsBudget(r)
	var mergedFields []string
	for attempt := range 20 {
		value.Proxy.QuickLeave = attempt%2 == 0
		value.Proxy.Debug = attempt%3 == 0
		if err := r.RecordConfiguration(t.Context(), value, false, nil); !errors.Is(err, errResearchNotQueued) {
			t.Fatalf("rate-limited save %d returned %v, want %v", attempt, err, errResearchNotQueued)
		}
		undelivered := loadResearchStateOfReporter(t, r).UndeliveredConfigurationReport
		if undelivered == nil || undelivered.PreviousRevision != 1 {
			t.Fatalf("save %d undelivered report %+v, want one report since revision 1", attempt, undelivered)
		}
		if attempt > 0 && !reflect.DeepEqual(undelivered.ChangedFields, mergedFields) {
			t.Fatalf("save %d grew the undelivered fields from %v to %v", attempt, mergedFields, undelivered.ChangedFields)
		}
		mergedFields = undelivered.ChangedFields
	}

	return mergedFields
}

func TestRepeatedlyUndeliveredConfigurationChangesMergeIntoOneBoundedReport(t *testing.T) {
	r, transport := researchReporter(t)
	mergedFields := saveTogglingProxyFieldsWhileRateLimited(t, r)
	if !reflect.DeepEqual(mergedFields, []string{"proxy.debug", "proxy.quickLeave"}) {
		t.Fatalf("merged undelivered fields %v, want both changed proxy fields", mergedFields)
	}
	restorePresetsBudget(r)
	if err := r.RecordObservation(t.Context(), Observation{Active: true}); err != nil {
		t.Fatal(err)
	}
	report := reportAt(t, transport, 1)
	assertEqual(t, "merged report kind", report.Kind, "configuration")
	assertEqual(t, "merged previous revision", report.PreviousRevision, uint64(1))
	assertEqual(t, "merged revision", report.Revision, loadResearchStateOfReporter(t, r).Revision)
	if !reflect.DeepEqual(report.ChangedFields, mergedFields) {
		t.Fatalf("merged report fields %v, want %v", report.ChangedFields, mergedFields)
	}
}

func TestResearchStateWithoutTheUndeliveredMarkerSendsNoConfigurationRetry(t *testing.T) {
	r, transport := researchReporter(t)
	path := filepath.Join(r.stateDir, "telemetry-research.json")
	data, err := json.Marshal(&researchState{
		ID: "0123456789abcdef0123456789abcdef", Revision: 3, AppliedRevision: 3,
		Fingerprint: "saved", AppliedFingerprint: "saved", Settings: normalized(configtest.Custom()),
	})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("undelivered_configuration_report")) {
		t.Fatalf("state written before the undelivered marker carries it: %s", data)
	}
	if err := atomicfile.Write(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.RecordObservation(t.Context(), Observation{Active: true}); err != nil {
		t.Fatal(err)
	}
	if kinds := researchReportKinds(transport); !reflect.DeepEqual(kinds, []string{"observation"}) {
		t.Fatalf("research reports %v, want only the observation", kinds)
	}
	if state := loadResearchStateOfReporter(t, r); state.Revision != 3 || state.UndeliveredConfigurationReport != nil {
		t.Fatalf("observation changed the marker-less state: %+v", state)
	}
}

func TestMarkingAnOlderRevisionDeliveredKeepsTheNewerUndeliveredChanges(t *testing.T) {
	r, _ := researchReporter(t)
	value := configtest.Custom()
	exhaustPresetsBudget(r)
	_ = r.RecordConfiguration(t.Context(), value, true, nil)
	revisionOne := loadResearchStateOfReporter(t, r)
	older, _ := revisionOne.undeliveredConfigurationReportToRetry()
	value.Proxy.QuickLeave = !value.Proxy.QuickLeave
	_ = r.RecordConfiguration(t.Context(), value, true, nil)
	if err := r.markConfigurationReportDelivered(older); err != nil {
		t.Fatal(err)
	}
	undelivered := loadResearchStateOfReporter(t, r).UndeliveredConfigurationReport
	if undelivered == nil || undelivered.PreviousRevision != 0 {
		t.Fatalf("older delivery cleared revision 2: %+v", undelivered)
	}
}

func TestMarkingAConfigurationReportDeliveredReportsALockedState(t *testing.T) {
	r, _ := researchReporter(t)
	exhaustPresetsBudget(r)
	_ = r.RecordConfiguration(t.Context(), configtest.Custom(), true, nil)
	state := loadResearchStateOfReporter(t, r)
	report, _ := state.undeliveredConfigurationReportToRetry()
	lock, err := acquireResearchLock(r.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.release()
	if err := r.markConfigurationReportDelivered(report); err == nil || !strings.Contains(err.Error(), "mark configuration revision 1 delivered") {
		t.Fatalf("locked state returned %v, want the delivery marker failure", err)
	}
}
