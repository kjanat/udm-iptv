package network

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

// sysctlRoot is the per-interface IPv6 knob directory.
const sysctlRoot = "/proc/sys/net/ipv6/conf"

// A forwarding interface ignores Router Advertisements unless accept_ra is 2.
const acceptRAWhileForwarding = "2"

// Restore puts back the values EnableIPv6Multicast replaced.
type Restore func() error

// EnableIPv6Multicast prepares the interfaces MLD needs and returns the
// function that puts back the values the knobs held before the first run.
func EnableIPv6Multicast(value config.Config, sysctlBaselinePath string) (Restore, error) {
	knobs := map[string]string{}
	if value.Proxy.MLDVersion != 0 {
		knobs = ipv6Knobs(value)
	}

	return enableKnobsWithPersistedBaseline(knobs, sysctlBaselinePath)
}

func enableKnobsWithPersistedBaseline(knobs map[string]string, sysctlBaselinePath string) (Restore, error) {
	baseline, err := loadSysctlBaseline(sysctlBaselinePath)
	if err != nil {
		return func() error { return nil }, err
	}
	restore := func() error { return restoreSysctlBaseline(sysctlBaselinePath, baseline) }
	baselineGrew := false
	for path := range knobs {
		if _, known := baseline[path]; known {
			continue
		}
		was, err := readSysctl(path)
		if err != nil {
			return restore, err
		}
		baseline[path] = was
		baselineGrew = true
	}
	if baselineGrew {
		if err := saveSysctlBaseline(sysctlBaselinePath, baseline); err != nil {
			return restore, err
		}
	}
	for path, want := range knobs {
		if err := setSysctl(path, want); err != nil {
			return restore, err
		}
	}

	return restore, nil
}

func loadSysctlBaseline(sysctlBaselinePath string) (map[string]string, error) {
	baseline := map[string]string{}
	data, err := os.ReadFile(sysctlBaselinePath)
	if errors.Is(err, os.ErrNotExist) {
		return baseline, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the IPv6 sysctl baseline file: %w", err)
	}
	if err := json.Unmarshal(data, &baseline); err != nil {
		return nil, fmt.Errorf("parse the IPv6 sysctl baseline file %s: %w", sysctlBaselinePath, err)
	}

	return baseline, nil
}

func saveSysctlBaseline(sysctlBaselinePath string, baseline map[string]string) error {
	data, err := json.Marshal(baseline)
	if err != nil {
		return fmt.Errorf("encode the IPv6 sysctl baseline file: %w", err)
	}
	if err := atomicfile.Write(sysctlBaselinePath, data, filemode.PrivateFile); err != nil {
		return fmt.Errorf("write the IPv6 sysctl baseline file: %w", err)
	}

	return nil
}

func restoreSysctlBaseline(sysctlBaselinePath string, baseline map[string]string) error {
	var joined error
	for path, was := range baseline {
		err := writeSysctl(path, was)
		if errors.Is(err, os.ErrNotExist) {
			delete(baseline, path)
			continue
		}
		joined = errors.Join(joined, err)
	}
	if joined != nil {
		return errors.Join(joined, saveSysctlBaseline(sysctlBaselinePath, baseline))
	}
	if err := os.Remove(sysctlBaselinePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove the IPv6 sysctl baseline file: %w", err)
	}

	return nil
}

// ipv6Knobs maps each knob MLD needs to the value it needs.
func ipv6Knobs(value config.Config) map[string]string {
	target := Target(value)
	knobs := map[string]string{
		filepath.Join(sysctlRoot, target, "forwarding"): "1",
		filepath.Join(sysctlRoot, target, "accept_ra"):  acceptRAWhileForwarding,
	}
	for _, name := range value.LAN.Interfaces {
		knobs[filepath.Join(sysctlRoot, name, "forwarding")] = "1"
	}

	return knobs
}

// IPv6MulticastState reads the knobs EnableIPv6Multicast sets, keyed by the
// interface and knob name the kernel exposes them under. A knob the kernel
// does not expose is left out.
func IPv6MulticastState(value config.Config) map[string]string {
	state := map[string]string{}
	for path := range ipv6Knobs(value) {
		current, err := readSysctl(path)
		if err != nil {
			continue
		}
		state[filepath.Join(filepath.Base(filepath.Dir(path)), filepath.Base(path))] = current
	}

	return state
}

func setSysctl(path, want string) error {
	was, err := readSysctl(path)
	if err != nil {
		return err
	}
	if was == want {
		return nil
	}

	return writeSysctl(path, want)
}

func readSysctl(path string) (string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}

	return strings.TrimSpace(string(content)), nil
}

// A /proc entry is written in place, so it cannot be replaced atomically.
func writeSysctl(path, value string) error {
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = file.Close() }()
	if _, err := file.WriteString(value); err != nil {
		return fmt.Errorf("write %s to %s: %w", value, path, err)
	}

	return nil
}
