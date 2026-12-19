package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

func startProxy(command *exec.Cmd, path string, state RuntimeState) (*managedProcess, error) {
	process, err := startProcess(command)
	if err != nil {
		return nil, fmt.Errorf("start proxy: %w", err)
	}
	state.ProxyPID = command.Process.Pid
	if err := writeRuntimeState(path, state); err != nil {
		return nil, errors.Join(err, process.stop())
	}
	return process, nil
}

func startProxyReleaseItsTerminalAndRemoveTheRuntimeStateOnEveryFailureOrStop(command *exec.Cmd, output *processOutput, path string, state RuntimeState) (*managedProcess, func() error, error) {
	process, err := startProxy(command, path, state)
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("start %s: %w", state.Proxy, err), output.finish())
	}
	if err := output.started(); err != nil {
		removeIgnoringError(path)

		return nil, nil, errors.Join(err, process.stop(), output.finish())
	}

	return process, func() error {
		removeIgnoringError(path)

		return errors.Join(process.stop(), output.finish())
	}, nil
}

func writeRuntimeState(path string, state RuntimeState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode daemon runtime state: %w", err)
	}
	if err := atomicfile.Write(path, append(data, '\n'), filemode.SharedFile); err != nil {
		return fmt.Errorf("save daemon runtime state: %w", err)
	}
	return nil
}
