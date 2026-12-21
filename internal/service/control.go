package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/godbus/dbus/v5"
)

var (
	errJobNotDone = errors.New("finished with status")
	statusDone    = "done"
)

// NoSuchUnit reports whether err is systemd's "unit not found" D-Bus error.
func NoSuchUnit(err error) bool {
	var dbusError *dbus.Error
	var value dbus.Error
	const name = "org.freedesktop.systemd1.NoSuchUnit"
	return errors.As(err, &dbusError) && dbusError.Name == name || errors.As(err, &value) && value.Name == name
}

// SystemdUnitJobConnection is the systemd interface that submits start, stop and restart jobs.
type SystemdUnitJobConnection interface {
	StartUnitContext(context.Context, string, string, chan<- string) (int, error)
	StopUnitContext(context.Context, string, string, chan<- string) (int, error)
	RestartUnitContext(context.Context, string, string, chan<- string) (int, error)
}

type systemdUnitJobType struct {
	name   string
	submit func(SystemdUnitJobConnection, context.Context, string, string, chan<- string) (int, error)
}

var (
	systemdStartUnitJob   = systemdUnitJobType{name: "start", submit: SystemdUnitJobConnection.StartUnitContext}
	systemdStopUnitJob    = systemdUnitJobType{name: "stop", submit: SystemdUnitJobConnection.StopUnitContext}
	systemdRestartUnitJob = systemdUnitJobType{name: "restart", submit: SystemdUnitJobConnection.RestartUnitContext}
)

// Stop stops unit and waits for systemd to report the job finished.
func Stop(ctx context.Context, connection SystemdUnitJobConnection, unit string) error {
	return runUnitJob(ctx, connection, systemdStopUnitJob, unit)
}

// Restart restarts unit and waits for systemd to report the job finished.
func Restart(ctx context.Context, connection SystemdUnitJobConnection, unit string) error {
	return runUnitJob(ctx, connection, systemdRestartUnitJob, unit)
}

func runUnitJob(ctx context.Context, connection SystemdUnitJobConnection, jobType systemdUnitJobType, unit string) error {
	result := make(chan string, 1)
	if _, err := jobType.submit(connection, ctx, unit, "replace", result); err != nil {
		return fmt.Errorf("submit %s job for %s: %w", jobType.name, unit, err)
	}
	return waitUnitJob(ctx, jobType, result, unit)
}

func waitUnitJob(ctx context.Context, jobType systemdUnitJobType, result <-chan string, unit string) error {
	select {
	case status := <-result:
		if status != statusDone {
			return fmt.Errorf("%s %w %s for %s", jobType.name, errJobNotDone, status, unit)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for %s job for %s: %w", jobType.name, unit, ctx.Err())
	}
}
