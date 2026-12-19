package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kjanat/udm-iptv/internal/mroute"
)

var (
	errDBusUnavailable = errors.New("D-Bus unavailable")
	errStartWaiting    = errors.New("start waiting")
	errServiceMasked   = errors.New("service is masked")
)

func healthyProperties() map[string]any {
	return map[string]any{
		"LoadState": "loaded", "UnitFileState": "enabled", "ActiveState": "active",
		"SubState": "running", "MainPID": uint32(100), "NRestarts": uint32(2),
	}
}

// Enablement decides whether udm-iptv starts at boot. A running service that
// an administrator disabled, or enabled for this boot only, is healthy.
func TestHealthRequiresALoadedRunningService(t *testing.T) {
	t.Parallel()
	for _, unitFileState := range []any{"disabled", "enabled-runtime", nil} {
		properties := healthyProperties()
		properties["UnitFileState"] = unitFileState
		if _, err := checkedHealthSample(properties, RuntimeState{ProxyPID: 101}, true); err != nil {
			t.Errorf("rejected running service with UnitFileState=%v: %v", unitFileState, err)
		}
	}
	for _, test := range []struct {
		field string
		value any
	}{
		{"LoadState", "masked"},
		{"LoadState", "not-found"},
		{"ActiveState", "failed"},
		{"ActiveState", "activating"},
		{"SubState", "exited"},
		{"MainPID", uint32(0)},
	} {
		properties := healthyProperties()
		properties[test.field] = test.value
		if _, err := checkedHealthSample(properties, RuntimeState{ProxyPID: 101}, true); err == nil {
			t.Errorf("accepted unhealthy %s=%v", test.field, test.value)
		}
	}
	if _, err := checkedHealthSample(healthyProperties(), RuntimeState{ProxyPID: 101}, false); err == nil {
		t.Fatal("accepted dead proxy")
	}
	sample, err := checkedHealthSample(healthyProperties(), RuntimeState{ProxyPID: 101}, true)
	if err != nil || sample.restarts != 2 {
		t.Fatalf("healthy service: %+v, %v", sample, err)
	}
}

// healthScenario is what a second reading of the service reports.
type healthScenario struct {
	name      string
	property  string
	value     any
	proxyExit bool
	proxyPID  int
	readError bool
	healthy   bool
}

func (scenario healthScenario) read() (healthSample, error) {
	if scenario.readError {
		return healthSample{}, errDBusUnavailable
	}
	properties := healthyProperties()
	if scenario.property != "" {
		properties[scenario.property] = scenario.value
	}
	state := RuntimeState{ProxyPID: 101}
	if scenario.proxyPID != 0 {
		state.ProxyPID = scenario.proxyPID
	}

	return checkedHealthSample(properties, state, !scenario.proxyExit)
}

func TestHealthRechecksBeforeSuccess(t *testing.T) {
	t.Parallel()
	for _, test := range []healthScenario{
		{name: "healthy", healthy: true},
		{name: "disabled", property: "UnitFileState", value: "disabled", healthy: true},
		{name: "masked", property: "LoadState", value: "masked"},
		{name: "inactive", property: "ActiveState", value: "inactive"},
		{name: "proxy-exit", proxyExit: true},
		{name: "proxy-restart", proxyPID: 102},
		{name: "daemon-restart", property: "MainPID", value: uint32(200)},
		{name: "restart-counter", property: "NRestarts", value: uint32(3)},
		{name: "read-error", readError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			err := observeServiceHealth(context.Background(), time.Second, 0, time.Millisecond, consecutiveUnreadableProxyInterfaceHealthSamplesBeforeFailure, func(context.Context) (healthSample, error) {
				calls++
				if calls == 1 {
					return checkedHealthSample(healthyProperties(), RuntimeState{ProxyPID: 101}, true)
				}

				return test.read()
			})
			if calls != 2 {
				t.Fatalf("expected final recheck, got %d reads", calls)
			}
			if (err == nil) != test.healthy {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

func TestHealthWaitsForStartupAndObservation(t *testing.T) {
	t.Parallel()
	calls := 0
	start := time.Now()
	stable := 5 * time.Millisecond
	err := observeServiceHealth(context.Background(), time.Second, stable, time.Millisecond, consecutiveUnreadableProxyInterfaceHealthSamplesBeforeFailure, func(context.Context) (healthSample, error) {
		calls++
		if calls == 1 {
			return healthSample{}, errStartWaiting
		}

		return checkedHealthSample(healthyProperties(), RuntimeState{ProxyPID: 101}, true)
	})
	if err != nil || calls < 3 || time.Since(start) < stable {
		t.Fatalf("observation ended early: calls=%d, err=%v", calls, err)
	}
}

func TestHealthTimeoutIncludesReason(t *testing.T) {
	t.Parallel()
	err := observeServiceHealth(context.Background(), 0, 0, time.Millisecond, consecutiveUnreadableProxyInterfaceHealthSamplesBeforeFailure, func(context.Context) (healthSample, error) {
		return healthSample{}, errServiceMasked
	})
	if err == nil || !strings.Contains(err.Error(), "masked") {
		t.Fatalf("missing failure reason: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = observeServiceHealth(ctx, time.Second, time.Second, time.Millisecond, consecutiveUnreadableProxyInterfaceHealthSamplesBeforeFailure, func(context.Context) (healthSample, error) {
		t.Fatal("read after cancellation")

		return healthSample{}, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
}

func healthySampleWithProxyInterfaceEvidence(evidence error) (healthSample, error) {
	sample, err := checkedHealthSample(healthyProperties(), RuntimeState{ProxyPID: 101}, true)
	if err != nil {
		return sample, err
	}

	return sample, evidence
}

func TestHealthOutlivesUnreadableProxyInterfaceSamplesShorterThanTheBound(t *testing.T) {
	t.Parallel()
	for name, unreadable := range map[string]func(call int) bool{
		"one unreadable sample inside the stability window": func(call int) bool { return call == 2 },
		"unreadable streaks between readable samples":       func(call int) bool { return call > 1 && call%5 != 0 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			err := observeServiceHealth(t.Context(), time.Second, 20*time.Millisecond, time.Millisecond, 5, func(context.Context) (healthSample, error) {
				calls++
				if unreadable(calls) {
					return healthySampleWithProxyInterfaceEvidence(unreadableProxyInterfaceSample(calls))
				}

				return healthySampleWithProxyInterfaceEvidence(nil)
			})
			if err != nil {
				t.Fatalf("unreadable samples shorter than the bound failed health after %d reads: %v", calls, err)
			}
		})
	}
}

func TestHealthFailsWithTheLastCauseWhenProxyInterfaceEvidenceStaysUnreadable(t *testing.T) {
	t.Parallel()
	for name, stable := range map[string]time.Duration{
		"inside the stability window":     time.Minute,
		"after the stability window ends": 0,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			err := observeServiceHealth(t.Context(), time.Second, stable, time.Millisecond, 5, func(context.Context) (healthSample, error) {
				calls++
				if calls == 1 {
					return healthySampleWithProxyInterfaceEvidence(nil)
				}

				return healthySampleWithProxyInterfaceEvidence(unreadableProxyInterfaceSample(calls))
			})
			if calls != 6 {
				t.Fatalf("health failed after %d reads, want 1 ready and 5 unreadable: %v", calls, err)
			}
			if !errors.Is(err, mroute.ErrTableUnreadable) || !strings.Contains(err.Error(), "sample 6 failed") {
				t.Fatalf("persistent unreadable proxy interface tables lost their last cause: %v", err)
			}
		})
	}
}

func TestHealthFailsAtOnceWhenProxyInterfaceRegistrationIsLostInsideTheStabilityWindow(t *testing.T) {
	t.Parallel()
	complete := mroute.Interfaces{Names: []string{"br0", "br2", "iptv"}}
	for name, test := range map[string]struct {
		state ProxyInterfaces
		want  string
	}{
		"interface gone": {ProxyInterfaces{IPv4: mroute.Interfaces{Names: []string{"br0", "iptv"}}}, "br2"},
		"IPv6 interface gone beside an unreadable IPv4 table": {
			ProxyInterfaces{IPv4: mroute.Interfaces{Error: "read net/ip_mr_vif: busy"}, IPv6: &mroute.Interfaces{Names: []string{"iptv"}}},
			"IPv6: multicast interface not registered: br0, br2",
		},
		"running configuration differs": {ProxyInterfaces{IPv4: complete, ConfigError: "restart to apply settings"}, "restart to apply settings"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test.state.Expected = []string{"iptv", "br0", "br2"}
			calls := 0
			err := observeServiceHealth(t.Context(), time.Second, time.Minute, time.Millisecond, 5, func(context.Context) (healthSample, error) {
				calls++
				if calls == 1 {
					return healthySampleWithProxyInterfaceEvidence(nil)
				}

				return healthySampleWithProxyInterfaceEvidence(test.state.Check())
			})
			if calls != 2 || err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("reads=%d error=%v, want an immediate failure naming %q", calls, err, test.want)
			}
		})
	}
}

func TestHealthRequiresReadableProxyInterfaceEvidenceWhenTheStabilityWindowEnds(t *testing.T) {
	t.Parallel()
	calls := 0
	err := observeServiceHealth(t.Context(), time.Second, 0, time.Millisecond, 5, func(context.Context) (healthSample, error) {
		calls++
		if calls > 1 && calls < 5 {
			return healthySampleWithProxyInterfaceEvidence(unreadableProxyInterfaceSample(calls))
		}

		return healthySampleWithProxyInterfaceEvidence(nil)
	})
	if err != nil || calls != 5 {
		t.Fatalf("health settled after %d reads with %v, want success at the first readable read after the window", calls, err)
	}
}

func TestHealthReportsARestartBesideUnreadableProxyInterfaceEvidence(t *testing.T) {
	t.Parallel()
	calls := 0
	err := observeServiceHealth(t.Context(), time.Second, time.Minute, time.Millisecond, 5, func(context.Context) (healthSample, error) {
		calls++
		if calls == 1 {
			return healthySampleWithProxyInterfaceEvidence(nil)
		}
		properties := healthyProperties()
		properties["MainPID"] = uint32(200)
		sample, err := checkedHealthSample(properties, RuntimeState{ProxyPID: 101}, true)
		if err != nil {
			return sample, err
		}

		return sample, unreadableProxyInterfaceSample(calls)
	})
	if calls != 2 || !errors.Is(err, errServiceRestarted) {
		t.Fatalf("reads=%d error=%v, want an immediate restart failure", calls, err)
	}
}
