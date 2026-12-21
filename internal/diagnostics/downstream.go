package diagnostics

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"path"
	"strconv"
	"strings"
	"syscall"
	"unicode"

	"github.com/kjanat/udm-iptv/internal/config"
)

const (
	sysfsValueLimit    = 64
	valueUnknown       = "unknown"
	linkDown           = "down"
	linkLowerLayerDown = "lowerlayerdown"
)

var linkOperStates = map[string]string{"up": "up", linkDown: linkDown, valueUnknown: valueUnknown, linkLowerLayerDown: linkLowerLayerDown, "dormant": "dormant"}

type downstreamStatus struct {
	Interface string `json:"interface"`
	Link      string `json:"link"`
	Snooping  string `json:"snooping"`
	Querier   string `json:"querier"`
}

func inspectDownstream(system fs.FS, interfaces []string) []downstreamStatus {
	result := make([]downstreamStatus, 0, len(interfaces))
	flags := map[string]string{"0": "disabled", "1": "enabled"}
	for _, name := range interfaces {
		base := path.Join("class/net", name)
		status := downstreamStatus{
			Interface: name,
			Link:      readSysfsToken(system, path.Join(base, "operstate"), linkOperStates),
			Snooping:  readSysfsToken(system, path.Join(base, "bridge/multicast_snooping"), flags),
			Querier:   readSysfsToken(system, path.Join(base, "bridge/multicast_querier"), flags),
		}
		result = append(result, status)
	}

	return result
}

func (r reportRenderer) downstream(value Snapshot) string {
	var output strings.Builder
	output.WriteString("\n" + r.text(ReportHeading, "Downstream checks") + "\n")
	for _, link := range value.Downstream {
		output.WriteString(r.downstreamLink(link))
		output.WriteByte('\n')
	}
	fmt.Fprintf(&output, "Switch: %s\n", fallbackText(value.Switches))
	fmt.Fprintf(&output, "Native UniFi proxy: %s\n", fallbackText(value.NativeProxy))
	fmt.Fprintf(&output, "Forwarding: %s\n", fallbackText(value.Playback))

	return output.String()
}

func inspectSwitch(system fs.FS, firmware string) string {
	ports, err := switchPorts(system)
	state := "no local switch interfaces"
	switch {
	case err != nil:
		state = "local switch interfaces unavailable: " + err.Error()
	case len(ports) > 0:
		state = strings.Join(ports, ", ")
	}
	if firmware == "" {
		return state
	}

	return "firmware " + firmware + ", " + state
}

func switchPorts(system fs.FS) ([]string, error) {
	entries, err := fs.ReadDir(system, "class/net")
	if err != nil {
		return nil, fmt.Errorf("read class/net: %w", err)
	}
	var ports []string
	for _, entry := range entries {
		name := entry.Name()
		if !isSwitchDevice(name) {
			continue
		}
		state := readSysfsToken(system, path.Join("class/net", name, "operstate"), linkOperStates)
		if state == "" {
			state = "absent"
		}
		ports = append(ports, name+" "+state)
	}

	return ports, nil
}

func isSwitchDevice(name string) bool {
	rest, ok := strings.CutPrefix(name, "switch")
	if !ok || rest == "" {
		return false
	}
	for _, r := range rest {
		if !unicode.IsDigit(r) {
			return false
		}
	}

	return true
}

func formatNativeProxy(unitLoaded bool, activeState string, extra []int, scanned error) string {
	unit := "igmpproxy.service not loaded"
	if unitLoaded {
		if activeState == "" {
			activeState = valueUnknown
		}
		unit = "igmpproxy.service " + activeState
	}
	return unit + ", " + formatProxyScan(extra, scanned)
}

func formatProxyScan(extra []int, scanned error) string {
	parts := make([]string, 0, len(extra))
	for _, pid := range extra {
		parts = append(parts, strconv.Itoa(pid))
	}
	result := "no extra proxy processes"
	if len(extra) > 0 {
		result = "extra proxy pids " + strings.Join(parts, " ")
	}
	if scanned != nil {
		if len(extra) == 0 {
			return "extra proxy processes unavailable: " + scanned.Error()
		}
		result += "; incomplete process scan: " + scanned.Error()
	}
	return result
}

func extraProxyPIDs(processes fs.FS, ours int) ([]int, error) {
	entries, err := fs.ReadDir(processes, ".")
	if err != nil {
		return nil, fmt.Errorf("read /proc: %w", err)
	}
	var extra []int
	var readErrors error
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == ours {
			continue
		}
		comm, err := fs.ReadFile(processes, path.Join(entry.Name(), "comm"))
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ESRCH) {
				readErrors = errors.Join(readErrors, fmt.Errorf("/proc: %w", err))
			}
			continue
		}
		switch strings.TrimSpace(string(comm)) {
		case config.ProxyImproxy, config.ProxyIgmpproxy:
			extra = append(extra, pid)
		}
	}

	return extra, readErrors
}

func formatReceivers(usage *MulticastInfo, receivers string, groups *int) string {
	routes := "multicast routes unavailable"
	if usage != nil {
		routes = fmt.Sprintf("%d multicast routes (%d packets)", usage.Routes, usage.Packets)
	}
	membership := "router's own LAN group memberships unavailable"
	if groups != nil {
		membership = strconv.Itoa(*groups) + " LAN groups joined by the router itself"
	}

	return routes + "; receivers: " + receivers + "; " + membership
}

// receiverSummary counts, per LAN bridge, the groups its member ports joined
// according to the bridge MDB. The bridge's own host entry is left out.
func receiverSummary(memberships *[]Membership, lan []string) string {
	if memberships == nil {
		return "bridge MDB unavailable"
	}
	parts := make([]string, 0, len(lan))
	for _, bridge := range lan {
		groups, ports := map[string]bool{}, map[string]bool{}
		for _, entry := range *memberships {
			if entry.Bridge != bridge || entry.Port == bridge || linkLocalGroup(entry.Group) {
				continue
			}
			groups[entry.Group] = true
			ports[entry.Port] = true
		}
		if len(groups) == 0 {
			parts = append(parts, bridge+": none")

			continue
		}
		parts = append(parts, bridge+": "+plural(len(groups), "group")+" on "+plural(len(ports), "port"))
	}

	return strings.Join(parts, ", ")
}

func linkLocalGroup(group string) bool {
	address, err := netip.ParseAddr(group)

	return err == nil && address.IsLinkLocalMulticast()
}

func plural(count int, noun string) string {
	if count == 1 {
		return "1 " + noun
	}

	return strconv.Itoa(count) + " " + noun + "s"
}

func countLANIGMPGroups(table string, lan []string) int {
	wanted := make(map[string]bool, len(lan))
	for _, name := range lan {
		wanted[name] = true
	}
	linkLocal := netip.MustParsePrefix("224.0.0.0/24")
	count := 0
	current := ""
	for line := range strings.SplitSeq(strings.TrimSpace(table), "\n") {
		fields := strings.Fields(line)
		if name, ok := igmpDevice(fields); ok {
			current = name
			continue
		}
		if !wanted[current] || len(fields) == 0 {
			continue
		}
		group, ok := igmpGroup(fields[0])
		if !ok || linkLocal.Contains(group) {
			continue
		}
		count++
	}

	return count
}

func igmpDevice(fields []string) (string, bool) {
	for i, field := range fields {
		if field == ":" && i > 0 {
			return fields[i-1], true
		}
		if strings.HasSuffix(field, ":") && field != ":" {
			return strings.TrimSuffix(field, ":"), true
		}
	}

	return "", false
}

func igmpGroup(token string) (netip.Addr, bool) {
	value, err := strconv.ParseUint(token, 16, 32)
	if err != nil {
		return netip.Addr{}, false
	}
	var raw [4]byte
	binary.LittleEndian.PutUint32(raw[:], uint32(value))

	return netip.AddrFrom4(raw), true
}

func (r reportRenderer) downstreamLink(link downstreamStatus) string {
	var parts []string
	if link.Link != "" {
		parts = append(parts, "link="+r.text(linkRole(link.Link), link.Link))
	}
	if link.Snooping != "" {
		parts = append(parts, "snooping="+link.Snooping)
	}
	if link.Querier != "" {
		parts = append(parts, "querier="+link.Querier)
	}
	if len(parts) == 0 {
		return link.Interface + ": no sysfs"
	}

	return link.Interface + ": " + strings.Join(parts, ", ")
}

func readSysfsToken(system fs.FS, name string, choices map[string]string) string {
	file, err := system.Open(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ""
		}
		return "unavailable: " + err.Error()
	}
	defer closeIgnoringError(file)
	data, err := io.ReadAll(io.LimitReader(file, sysfsValueLimit+1))
	if err != nil {
		return fmt.Sprintf("unavailable: %v (partial=%q)", err, data)
	}
	if len(data) > sysfsValueLimit {
		return fmt.Sprintf("truncated after %d bytes: %q", sysfsValueLimit, data[:sysfsValueLimit])
	}
	token := strings.TrimSpace(string(data))
	if value, ok := choices[token]; ok {
		return value
	}
	if token == "" {
		return "unrecognized: empty value"
	}

	return fmt.Sprintf("unrecognized: %q", token)
}
