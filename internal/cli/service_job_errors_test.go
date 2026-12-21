package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/kjanat/udm-iptv/internal/service"
)

type serviceJobFailingLifecycleConnection struct {
	service.LifecycleConnection
}

func serviceJobResultFor(unit string) string {
	if strings.HasSuffix(unit, ".timer") {
		return "done"
	}

	return "failed"
}

func (serviceJobFailingLifecycleConnection) StartUnitContext(_ context.Context, unit, _ string, result chan<- string) (int, error) {
	result <- serviceJobResultFor(unit)
	return 1, nil
}

func (serviceJobFailingLifecycleConnection) StopUnitContext(_ context.Context, unit, _ string, result chan<- string) (int, error) {
	result <- serviceJobResultFor(unit)
	return 1, nil
}

func (serviceJobFailingLifecycleConnection) RestartUnitContext(_ context.Context, unit, _ string, result chan<- string) (int, error) {
	result <- serviceJobResultFor(unit)
	return 1, nil
}

func TestFailedServiceJobErrorsNameTheUnitOnce(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(context.Context, service.LifecycleConnection) error{
		"start":   startIPTVService,
		"restart": restartIPTVService,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := run(t.Context(), serviceJobFailingLifecycleConnection{})
			if err == nil {
				t.Fatal("a failed systemd job reported success")
			}
			if !strings.Contains(err.Error(), name+" finished with status failed") {
				t.Fatalf("error = %q, want the %s job status", err, name)
			}
			if count := strings.Count(err.Error(), service.Unit); count != 1 {
				t.Fatalf("error = %q names %s %d times, want once", err, service.Unit, count)
			}
		})
	}
}
