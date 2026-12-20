package service

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/godbus/dbus/v5"
)

type unansweredSystemdUnitJobConnection struct {
	submitError error
}

func (c unansweredSystemdUnitJobConnection) StartUnitContext(context.Context, string, string, chan<- string) (int, error) {
	return 1, c.submitError
}

func (c unansweredSystemdUnitJobConnection) StopUnitContext(context.Context, string, string, chan<- string) (int, error) {
	return 1, c.submitError
}

func (c unansweredSystemdUnitJobConnection) RestartUnitContext(context.Context, string, string, chan<- string) (int, error) {
	return 1, c.submitError
}

func TestStopAndRestartSubmitTheirOwnJobType(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(context.Context, SystemdUnitJobConnection, string) error{"stop": Stop, "restart": Restart} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bus := &lifecycleBus{}
			if err := run(t.Context(), bus, Unit); err != nil {
				t.Fatal(err)
			}
			if want := []string{name + " udm-iptv.service"}; !reflect.DeepEqual(bus.calls, want) {
				t.Fatalf("calls = %v, want %v", bus.calls, want)
			}
			failing := &lifecycleBus{serviceJobStatus: "failed"}
			err := run(t.Context(), failing, Unit)
			if !errors.Is(err, errJobNotDone) {
				t.Fatalf("error = %v, want errJobNotDone", err)
			}
			if want := name + " finished with status failed for udm-iptv.service"; err.Error() != want {
				t.Fatalf("error = %q, want %q", err, want)
			}
		})
	}
}

func TestUnitJobWaitEndsWithTheContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := Restart(ctx, unansweredSystemdUnitJobConnection{}, Unit)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if want := "wait for restart job for udm-iptv.service: context canceled"; err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
}

func TestStopOfAMissingUnitReportsNoSuchUnit(t *testing.T) {
	t.Parallel()
	missing := unansweredSystemdUnitJobConnection{submitError: dbus.Error{Name: "org.freedesktop.systemd1.NoSuchUnit"}}
	err := Stop(t.Context(), missing, Unit)
	if !NoSuchUnit(err) {
		t.Fatalf("error = %v, want NoSuchUnit", err)
	}
	if want := "submit stop job for udm-iptv.service: org.freedesktop.systemd1.NoSuchUnit"; err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
}
