package installer

import (
	"context"
	"strings"
	"testing"

	"github.com/kjanat/udm-iptv/internal/service"
)

type serviceJobFailingSystemdConnection struct {
	uninstallConnection
}

func serviceJobResultFor(unit string) string {
	if strings.HasSuffix(unit, ".timer") {
		return "done"
	}

	return "failed"
}

func (serviceJobFailingSystemdConnection) StartUnitContext(_ context.Context, unit, _ string, result chan<- string) (int, error) {
	result <- serviceJobResultFor(unit)
	return 1, nil
}

func (serviceJobFailingSystemdConnection) StopUnitContext(_ context.Context, unit, _ string, result chan<- string) (int, error) {
	result <- serviceJobResultFor(unit)
	return 1, nil
}

func (serviceJobFailingSystemdConnection) RestartUnitContext(_ context.Context, unit, _ string, result chan<- string) (int, error) {
	result <- serviceJobResultFor(unit)
	return 1, nil
}

func TestFailedServiceJobErrorsNameTheUnitOnce(t *testing.T) {
	t.Parallel()
	connection := serviceJobFailingSystemdConnection{}
	obsoleteUnitStop := obsoleteUnitControl{
		activeState: func(context.Context, string) (string, error) { return "active", nil },
		stop:        func(ctx context.Context, unit string) error { return service.Stop(ctx, connection, unit) },
	}
	for _, test := range []struct {
		name, jobType, unit string
		run                 func(context.Context) error
	}{
		{"activation restart", "restart", service.Unit, func(ctx context.Context) error { return restartInstalledService(ctx, connection) }},
		{"uninstall stop", "stop", service.Unit, uninstaller{connection: connection}.stopService},
		{"obsolete restore unit stop", "stop", obsoleteRestoreUnitName, func(ctx context.Context) error { return quiesceObsoleteRestoreUnit(ctx, obsoleteUnitStop) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := test.run(t.Context())
			if err == nil {
				t.Fatal("a failed systemd job reported success")
			}
			if !strings.Contains(err.Error(), test.jobType+" finished with status failed") {
				t.Fatalf("error = %q, want the %s job status", err, test.jobType)
			}
			if count := strings.Count(err.Error(), test.unit); count != 1 {
				t.Fatalf("error = %q names %s %d times, want once", err, test.unit, count)
			}
		})
	}
}
