package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

// DefaultPath is the default location of the persisted configuration file.
const DefaultPath = "/data/udm-iptv/config.json"

const (
	// DefaultKPNVLAN is the IPTV VLAN ID KPN assigns in the Netherlands.
	DefaultKPNVLAN = 4
	// DefaultIGMPVersion picks IGMPv3, which works for most current receivers.
	DefaultIGMPVersion = 3
	// MaxMLDVersion is MLDv2, the highest version improxy speaks.
	MaxMLDVersion = 2
	// DefaultTraceRate traces every operation; the per-minute limit bounds volume.
	DefaultTraceRate = 1
	// hostPrefixBits is the /32 prefix length for a single IPv4 host address.
	hostPrefixBits = 32
)

var (
	errTraceRateRange      = errors.New("telemetry trace rate must be between 0 and 1")
	errWANInterfaceName    = errors.New("WAN interface must be a valid Linux interface name")
	errWANVLANRange        = errors.New("WAN VLAN must be between 0 and 4094")
	errVLANInterfaceName   = errors.New("VLAN interface must be a valid Linux interface name")
	errVLANIsParent        = errors.New("VLAN interface must differ from its WAN parent interface")
	errNoLANInterface      = errors.New("at least one LAN interface is required")
	errProxyProgram        = errors.New("proxy must be improxy or igmpproxy")
	errMissingProxySources = errors.New("igmpproxy requires at least one proxy source range")
	// RFC 1112 section 6.2 forbids a host group address in the source field, so a
	// group range can never match a sender and igmpproxy's altnet cannot use one.
	errGroupAsProxySource   = errors.New("a multicast group is a destination, not a proxy source range")
	errIGMPVersion          = errors.New("IGMP version must be 2 or 3")
	errMLDVersion           = errors.New("MLD version must be 0 to leave IPv6 alone, or 1 or 2")
	errMLDNeedsIMProxy      = errors.New("only improxy forwards IPv6 multicast; igmpproxy has no MLD")
	errVLANMAC              = errors.New("VLAN MAC address must be a nonzero six-byte unicast Ethernet address")
	errStaticAddress        = errors.New("static address must be an IPv4 CIDR address")
	errDHCPWithStatic       = errors.New("DHCP and a static address are mutually exclusive")
	errRoutePolicy          = errors.New("DHCP route policy must be no-default, allow-default, nat-destinations or none")
	errInvalidLANInterface  = errors.New("invalid LAN interface")
	errLANIsUplink          = errors.New("LAN interface is the IPTV uplink")
	errInvalidNetworkPrefix = errors.New("invalid network prefix")
	errNotAnInterfaceName   = errors.New("is not a valid Linux interface name")
)

// Config is the persisted configuration file format. It is a superset of the
// legacy shell configuration, which is imported and converted to this format.
type Config struct {
	Profile   string    `json:"profile"`
	WAN       WAN       `json:"wan"`
	LAN       LAN       `json:"lan"`
	Proxy     Proxy     `json:"proxy"`
	Telemetry Telemetry `json:"telemetry"`
}

type configJSON struct {
	Profile   string          `json:"profile"`
	WAN       WAN             `json:"wan"`
	LAN       LAN             `json:"lan"`
	Proxy     Proxy           `json:"proxy"`
	Telemetry json.RawMessage `json:"telemetry"`
}

// UnmarshalJSON also accepts a saved allowDefaultRoute boolean.
func (value *WAN) UnmarshalJSON(data []byte) error {
	type plain WAN
	legacy := struct {
		*plain

		AllowDefaultRoute *bool `json:"allowDefaultRoute"`
	}{plain: (*plain)(value)}
	if err := json.Unmarshal(data, &legacy); err != nil {
		return fmt.Errorf("parse WAN configuration: %w", err)
	}
	if value.DHCPRoutes == "" {
		value.DHCPRoutes = RoutesNoDefault
		if legacy.AllowDefaultRoute != nil && *legacy.AllowDefaultRoute {
			value.DHCPRoutes = RoutesAllowDefault
		}
	}

	return nil
}

func decodeConfig(data []byte) (Config, error) {
	var parsed configJSON
	if err := json.Unmarshal(data, &parsed); err != nil {
		return Config{}, fmt.Errorf("parse configuration: %w", err)
	}
	value := Config{Profile: parsed.Profile, WAN: parsed.WAN, LAN: parsed.LAN, Proxy: parsed.Proxy}
	if len(parsed.Telemetry) == 0 || string(parsed.Telemetry) == "null" {
		value.Telemetry = defaultTelemetry()

		return value, nil
	}
	telemetry, err := decodeTelemetry(parsed.Telemetry)
	if err != nil {
		return Config{}, err
	}
	value.Telemetry = telemetry

	return value, nil
}

func decodeTelemetry(data []byte) (Telemetry, error) {
	value := defaultTelemetry()
	type raw Telemetry
	if err := json.Unmarshal(data, (*raw)(&value)); err != nil {
		return Telemetry{}, fmt.Errorf("parse configuration: %w", err)
	}
	value.Enabled = value.RemoteReportingConsented()

	return value, nil
}

// Telemetry holds the configuration for telemetry collection and reporting.
type Telemetry struct {
	Consent         TelemetryConsent `json:"consent,omitempty"`
	Presets         bool             `json:"presets"`
	NetworkIdentity bool             `json:"networkIdentity"`
	Enabled         bool             `json:"enabled"`
	Errors          bool             `json:"errors"`
	Logs            bool             `json:"logs"`
	Metrics         bool             `json:"metrics"`
	Tracing         bool             `json:"tracing"`
	TraceRate       float64          `json:"traceRate"`
}

// TelemetryConsent is the user's answer to the remote reporting question.
type TelemetryConsent string

// The wizard and the --telemetry flag write the answer to the reporting question.
const (
	TelemetryConsentUnanswered TelemetryConsent = ""
	TelemetryConsentGranted    TelemetryConsent = "granted"
	TelemetryConsentDeclined   TelemetryConsent = "declined"
)

// RemoteReportingConsented reports whether the user turned remote reporting on.
func (value Telemetry) RemoteReportingConsented() bool {
	return value.Enabled && value.Consent == TelemetryConsentGranted
}

// WithRecordedReportingAnswer returns value with the user's answer to the reporting question.
func (value Telemetry) WithRecordedReportingAnswer(remoteReportingAccepted bool) Telemetry {
	value.Enabled = remoteReportingAccepted
	value.Consent = TelemetryConsentDeclined
	if remoteReportingAccepted {
		value.Consent = TelemetryConsentGranted
		if !value.anyRemoteReportingCategorySelected() {
			value.Errors, value.Logs, value.Metrics, value.Tracing, value.Presets, value.NetworkIdentity = true, true, true, true, true, true
		}
	}

	return value
}

func (value Telemetry) anyRemoteReportingCategorySelected() bool {
	return value.Errors || value.Logs || value.Metrics || value.Tracing || value.Presets || value.NetworkIdentity
}

// WAN holds the configuration for the WAN interface, including VLAN settings,
// DHCP options, static address, NAT destinations, and static routes.
type WAN struct {
	Interface       string      `json:"interface"`
	VLAN            int         `json:"vlan"`
	VLANInterface   string      `json:"vlanInterface"`
	VLANMAC         string      `json:"vlanMAC,omitempty"`
	DHCP            bool        `json:"dhcp"`
	DHCPOptions     []string    `json:"dhcpOptions,omitempty"`
	DHCPRoutes      RoutePolicy `json:"dhcpRoutes"`
	StaticAddress   string      `json:"staticAddress,omitempty"`
	NATDestinations []string    `json:"natDestinations,omitempty"`
	StaticRoutes    []string    `json:"staticRoutes,omitempty"`
}

// RoutePolicy selects which routes a DHCP lease may install on the IPTV path.
// Whether a default route is permitted is a policy about the route, not about
// the option that carried it: a server can advertise one through RFC3442
// option 121 or through the Router option, and the policy treats both alike.
type RoutePolicy string

const (
	// RoutesNoDefault installs the advertised RFC3442 routes except a default
	// route, and adds no Router-option default.
	RoutesNoDefault RoutePolicy = "no-default"
	// RoutesAllowDefault also installs a default route, whether the lease
	// advertises it through RFC3442 or through the Router option.
	RoutesAllowDefault RoutePolicy = "allow-default"
	// RoutesNATDestinations behaves as RoutesAllowDefault, except that a lease
	// with a Router option and no RFC3442 routes sends only the configured NAT
	// destinations through that router.
	RoutesNATDestinations RoutePolicy = "nat-destinations"
	// RoutesNone installs no route from a lease at all.
	RoutesNone RoutePolicy = "none"
)

// AllowsDefault reports whether a lease may install a default route.
func (policy RoutePolicy) AllowsDefault() bool {
	return policy == RoutesAllowDefault || policy == RoutesNATDestinations
}

func (policy RoutePolicy) valid() bool {
	switch policy {
	case RoutesNoDefault, RoutesAllowDefault, RoutesNATDestinations, RoutesNone:
		return true
	default:
		return false
	}
}

// LAN holds the configuration for the LAN interface, including the list of
// interfaces.
type LAN struct {
	Interfaces []string `json:"interfaces"`
}

// Proxy holds the configuration for the multicast proxy: the program choice,
// the protocol versions, quick leave, debug mode and source ranges.
// MLDVersion 0 leaves IPv6 multicast alone.
type Proxy struct {
	Program      string   `json:"program"`
	IGMPVersion  int      `json:"igmpVersion"`
	MLDVersion   int      `json:"mldVersion,omitempty"`
	QuickLeave   bool     `json:"quickLeave"`
	Debug        bool     `json:"debug"`
	SourceRanges []string `json:"sourceRanges,omitempty"`
}

// genericBase holds the values every profile shares: the VLAN interface
// name, the route policy, the proxy and the telemetry defaults. The WAN
// port and the LAN bridges come from the console.
func genericBase() Config {
	return Config{
		WAN:       WAN{VLANInterface: "iptv", DHCPRoutes: RoutesNoDefault},
		Proxy:     Proxy{Program: ProxyImproxy, IGMPVersion: DefaultIGMPVersion},
		Telemetry: defaultTelemetry(),
	}
}

func defaultTelemetry() Telemetry {
	return Telemetry{TraceRate: DefaultTraceRate}
}

// Default is a configuration with no provider in it: the interface names and
// proxy settings every profile shares, and nothing a provider decides. Use it
// wherever the caller wants the shared defaults rather than a market.
func Default() Config {
	value := genericBase()
	value.Profile = ProfileCustom

	return value
}

// DefaultKPN is the kpn profile applied to the generic base. KPN is the
// primary market, so it seeds a fresh installation before the wizard runs.
// Callers that only want the shared defaults want Default instead.
func DefaultKPN() Config {
	kpn, _ := embedded().Profile(ProfileKPN)

	return kpn.Config
}

// Load reads and validates the configuration file at path.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read configuration: %w", err)
	}
	value, err := decodeConfig(data)
	if err != nil {
		return Config{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := value.Validate(); err != nil {
		return Config{}, fmt.Errorf("validate %s: %w", path, err)
	}

	return value, nil
}

// Save validates value and atomically writes it to path. The directory is
// created owner-only, which atomicfile does not assume.
func Save(path string, value Config) error {
	if err := value.Validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode configuration: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), filemode.PrivateDir); err != nil {
		return fmt.Errorf("create configuration directory for %s: %w", path, err)
	}

	if err := atomicfile.Write(path, append(data, '\n'), filemode.PrivateFile); err != nil {
		return fmt.Errorf("write configuration: %w", err)
	}

	return nil
}

var configChecks = []func(Config) error{
	validateTelemetrySampling,
	validateWANInterface,
	validateVLAN,
	validateLANPresence,
	validateProxy,
	validateWANAddressing,
	validateLANNames,
	validateLANTarget,
	validatePrefixLists,
}

// profileChecks leave out the port names a console supplies.
var profileChecks = []func(Config) error{
	validateTelemetrySampling,
	validateDictatedWANInterface,
	validateVLAN,
	validateProxy,
	validateWANAddressing,
	validateLANTarget,
	validatePrefixLists,
}

// Validate reports whether value is a consistent, applyable configuration.
func (value Config) Validate() error {
	return runChecks(value, configChecks)
}

func (value Config) validateProfile() error {
	return runChecks(value, profileChecks)
}

func runChecks(value Config, checks []func(Config) error) error {
	for _, check := range checks {
		if err := check(value); err != nil {
			return err
		}
	}

	return nil
}

func validateTelemetrySampling(value Config) error {
	if !(value.Telemetry.TraceRate >= 0 && value.Telemetry.TraceRate <= 1) {
		return errTraceRateRange
	}

	return nil
}

func validateWANInterface(value Config) error {
	if !validInterface(value.WAN.Interface) {
		return errWANInterfaceName
	}

	return nil
}

func validateDictatedWANInterface(value Config) error {
	if value.WAN.Interface == "" {
		return nil
	}

	return validateWANInterface(value)
}

func validateVLAN(value Config) error {
	if value.WAN.VLAN < 0 || value.WAN.VLAN > 4094 {
		return errWANVLANRange
	}
	if value.WAN.VLAN > 0 && !validInterface(value.WAN.VLANInterface) {
		return errVLANInterfaceName
	}
	if value.WAN.VLAN > 0 && value.WAN.VLANInterface == value.WAN.Interface {
		return errVLANIsParent
	}

	return nil
}

func validateLANPresence(value Config) error {
	if len(value.LAN.Interfaces) == 0 {
		return errNoLANInterface
	}

	return nil
}

// Only igmpproxy filters by source, through altnet. improxy has no equivalent
// and ignores SourceRanges entirely, so it is the one backend that needs none.
func validateProxy(value Config) error {
	if value.Proxy.Program != ProxyImproxy && value.Proxy.Program != ProxyIgmpproxy {
		return errProxyProgram
	}
	if value.Proxy.Program == ProxyIgmpproxy && len(value.Proxy.SourceRanges) == 0 {
		return errMissingProxySources
	}
	for _, prefix := range value.Proxy.SourceRanges {
		parsed, err := netip.ParsePrefix(prefix)
		if err == nil && parsed.Addr().IsMulticast() {
			return fmt.Errorf("%w %q", errGroupAsProxySource, prefix)
		}
	}
	if value.Proxy.IGMPVersion != 2 && value.Proxy.IGMPVersion != 3 {
		return errIGMPVersion
	}

	return validateMLD(value)
}

// A network can run a different version on each protocol, so IGMP and MLD
// are configured separately.
func validateMLD(value Config) error {
	if value.Proxy.MLDVersion < 0 || value.Proxy.MLDVersion > MaxMLDVersion {
		return errMLDVersion
	}
	if value.Proxy.MLDVersion != 0 && value.Proxy.Program != ProxyImproxy {
		return errMLDNeedsIMProxy
	}

	return nil
}

func validateWANAddressing(value Config) error {
	if err := ValidateVLANMAC(value.WAN.VLANMAC); err != nil {
		return err
	}
	if _, err := value.WAN.Addressing(); err != nil {
		return err
	}
	if !value.WAN.DHCPRoutes.valid() {
		return fmt.Errorf("%w %q", errRoutePolicy, value.WAN.DHCPRoutes)
	}

	return nil
}

// ValidateVLANMAC accepts an unset override or a kernel-assignable Ethernet MAC.
func ValidateVLANMAC(value string) error {
	if value == "" {
		return nil
	}
	address, err := net.ParseMAC(value)
	if err != nil || len(address) != 6 || address[0]&1 != 0 || slices.Equal(address, net.HardwareAddr{0, 0, 0, 0, 0, 0}) {
		return errVLANMAC
	}
	return nil
}

// Target returns the interface that carries IPTV traffic: the VLAN when
// tagging is enabled, otherwise the physical uplink.
func (value Config) Target() string {
	if value.WAN.VLAN > 0 {
		return value.WAN.VLANInterface
	}

	return value.WAN.Interface
}

// NormalizeAddressing drops the static address once DHCP owns the interface,
// so switching the addressing mode stays valid.
func NormalizeAddressing(value *Config) {
	if value.WAN.DHCP {
		value.WAN.StaticAddress = ""
	}
}

// IgmpproxyIGMPVersion is the only IGMP version igmpproxy queries with.
const IgmpproxyIGMPVersion = 2

// NormalizeProxy records the IGMP version igmpproxy will use whatever was chosen.
func NormalizeProxy(value *Config) {
	if value.Proxy.Program == ProxyIgmpproxy {
		value.Proxy.IGMPVersion = IgmpproxyIGMPVersion
	}
}

func validateLANNames(value Config) error {
	for _, name := range value.LAN.Interfaces {
		if !validInterface(name) {
			return fmt.Errorf("%w %q", errInvalidLANInterface, name)
		}
	}

	return nil
}

func validateLANTarget(value Config) error {
	target := value.Target()
	if target != "" && slices.Contains(value.LAN.Interfaces, target) {
		return fmt.Errorf("%w %q", errLANIsUplink, target)
	}

	return nil
}

func validatePrefixLists(value Config) error {
	for _, values := range [][]string{value.WAN.NATDestinations, value.Proxy.SourceRanges, value.WAN.StaticRoutes} {
		for _, prefix := range values {
			parsed, err := netip.ParsePrefix(prefix)
			if err != nil || !parsed.Addr().Is4() {
				return fmt.Errorf("%w %q", errInvalidNetworkPrefix, prefix)
			}
		}
	}

	return nil
}

// The kernel's dev_valid_name rejects a colon, a slash and whitespace in an interface name.
var interfacePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)

func validInterface(name string) bool {
	return name != "." && name != ".." && interfacePattern.MatchString(name)
}

// Clone returns a copy whose slices no longer alias value's.
func (value Config) Clone() Config {
	value.WAN.DHCPOptions = slices.Clone(value.WAN.DHCPOptions)
	value.WAN.NATDestinations = slices.Clone(value.WAN.NATDestinations)
	value.WAN.StaticRoutes = slices.Clone(value.WAN.StaticRoutes)
	value.Proxy.SourceRanges = slices.Clone(value.Proxy.SourceRanges)
	value.LAN.Interfaces = slices.Clone(value.LAN.Interfaces)

	return value
}

// ValidateInterfaceName reports whether name is a usable Linux interface name.
func ValidateInterfaceName(name string) error {
	if !validInterface(name) {
		return fmt.Errorf("%q %w", name, errNotAnInterfaceName)
	}

	return nil
}

// A legacy file's ${VAR:-…} expansions treat an empty assignment and a
// missing line alike, so these apply to both.
const (
	legacyVLAN          = 0
	legacyVLANInterface = "iptv"
	legacyProxyProgram  = ProxyIgmpproxy
	legacyIGMPVersion   = 2
)

var legacyDHCPOptions = []string{"-O", "staticroutes", "-V", "IPTV_RG"}

func legacyBase() Config {
	value := genericBase()
	value.Profile = profileLegacy
	value.WAN.VLAN = legacyVLAN
	value.WAN.VLANInterface = legacyVLANInterface
	value.Proxy.Program = legacyProxyProgram
	value.Proxy.IGMPVersion = legacyIGMPVersion

	return value
}

// A legacy file runs DHCP only on a tagged uplink, and applies its static
// address only when DHCP is disabled by name.
func applyLegacyWAN(value *Config, values map[string]string) {
	value.WAN.Interface = values["IPTV_WAN_INTERFACE"]
	if vlan, err := strconv.Atoi(values["IPTV_WAN_VLAN"]); err == nil {
		value.WAN.VLAN = vlan
	}
	value.WAN.VLANInterface = fallback(values["IPTV_WAN_VLAN_INTERFACE"], value.WAN.VLANInterface)
	value.WAN.VLANMAC = values["IPTV_WAN_VLAN_MAC"]
	disabled := values["IPTV_WAN_DHCP"] == legacyShellFalse
	value.WAN.DHCP = !disabled && value.WAN.VLAN > 0
	if value.WAN.DHCP {
		value.WAN.DHCPOptions = strings.Fields(fallback(values["IPTV_WAN_DHCP_OPTIONS"], strings.Join(legacyDHCPOptions, " ")))
	}
	if disabled {
		value.WAN.StaticAddress = values["IPTV_WAN_STATIC_IP"]
	}
	value.WAN.DHCPRoutes = legacyRoutePolicy(*value, values["NO_GATEWAY"])
	if value.WAN.DHCPRoutes == RoutesAllowDefault && values["IPTV_WAN_RANGES_GW_DEST"] == legacyShellTrue {
		value.WAN.DHCPRoutes = RoutesNATDestinations
	}
	value.WAN.NATDestinations = normalizeLegacyPrefixes(strings.Fields(values["IPTV_WAN_RANGES"]))
	value.WAN.StaticRoutes = normalizeLegacyPrefixes(strings.Fields(values["IPTV_STATIC_ROUTES"]))
	value.LAN.Interfaces = strings.Fields(values["IPTV_LAN_INTERFACES"])
}

// A legacy file's quickleave defaults on for igmpproxy and off for improxy.
func applyLegacyProxy(value *Config, values map[string]string) {
	value.Proxy.Program = fallback(values["IPTV_IGMPPROXY_PROGRAM"], legacyProxyProgram)
	if value.Proxy.Program != ProxyImproxy {
		value.Proxy.Program = legacyProxyProgram
	}
	value.Proxy.IGMPVersion = legacyIGMPVersion
	if values["IPTV_IGMPPROXY_IGMP_VERSION"] == "3" {
		value.Proxy.IGMPVersion = DefaultIGMPVersion
	}
	quickleave := values["IPTV_IGMPPROXY_DISABLE_QUICKLEAVE"]
	value.Proxy.QuickLeave = quickleave == legacyShellFalse || (quickleave == "" && value.Proxy.Program == legacyProxyProgram)
	value.Proxy.Debug = values["IPTV_IGMPPROXY_DEBUG"] == legacyShellTrue
}

// ImportLegacy converts the former shell configuration without executing it.
func ImportLegacy(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read legacy configuration: %w", err)
	}
	values, err := parseLegacyAssignments(string(data))
	if err != nil {
		return Config{}, err
	}
	value := legacyBase()
	value.Telemetry = telemetryWithLegacyReportingAnswer(value.Telemetry, values[legacyReportingAnswerKey])
	applyLegacyWAN(&value, values)
	applyLegacyProxy(&value, values)
	legacyLANSources := unicastPrefixes(normalizeLegacyPrefixes(strings.Fields(values["IPTV_LAN_RANGES"])))
	if value.Proxy.Program == ProxyIgmpproxy {
		value.Proxy.SourceRanges = mergePrefixes(unicastPrefixes(value.WAN.NATDestinations), legacyLANSources)
	}
	if profile, found := InferLegacyProfile(value); found {
		value.Profile = profile
		known, _ := embedded().Profile(profile)
		value.WAN.NATDestinations = append([]string(nil), known.Config.WAN.NATDestinations...)
		value.Proxy.SourceRanges = mergePrefixes(known.Config.Proxy.SourceRanges, legacyLANSources)
	}

	return value, value.validateProfile()
}

const (
	legacyReportingAnswerKey = "IPTV_TELEMETRY"
	legacyShellTrue          = "true"
	legacyShellFalse         = "false"
)

func telemetryWithLegacyReportingAnswer(settings Telemetry, legacyReportingAnswer string) Telemetry {
	switch legacyReportingAnswer {
	case legacyShellTrue:
		return settings.WithRecordedReportingAnswer(true)
	case legacyShellFalse:
		return settings.WithRecordedReportingAnswer(false)
	default:
		return settings
	}
}

func parseLegacyAssignments(text string) (map[string]string, error) {
	values := map[string]string{}
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, raw, ok := strings.Cut(line, "=")
		if !ok || !legacyKey(key) {
			continue
		}
		decoded, err := decodeLegacyValue(key, strings.TrimSpace(legacyValueWithoutComment(raw)))
		if err != nil {
			return nil, err
		}
		values[key] = decoded
	}

	return values, nil
}

func legacyKey(key string) bool {
	return strings.HasPrefix(key, "IPTV_") || key == "NO_GATEWAY"
}

// Shell comments start at an unquoted, unescaped word boundary. A hash inside
// a quoted value or an assignment word remains data; no shell code is run.
func legacyValueWithoutComment(raw string) string {
	var state legacyValueState
	boundary := false
	for index, char := range raw {
		if state.protected(char) {
			boundary = false
			continue
		}
		if char == '#' && boundary {
			return raw[:index]
		}
		boundary = char == ' ' || char == '\t'
	}

	return raw
}

type legacyValueState struct {
	quote   rune
	escaped bool
}

// protected tracks quoting without interpreting expansions or executing code.
func (state *legacyValueState) protected(char rune) bool {
	switch {
	case state.escaped:
		state.escaped = false
	case char == '\\' && state.quote != '\'':
		state.escaped = true
	case state.quote != 0:
		if char == state.quote {
			state.quote = 0
		}
	case char == '\'' || char == '"':
		state.quote = char
	default:
		return false
	}

	return true
}

func legacyRoutePolicy(value Config, noGateway string) RoutePolicy {
	switch {
	case legacyGatewayOptOut(value, noGateway):
		return RoutesNone
	case value.WAN.DHCP:
		return RoutesAllowDefault
	default:
		return RoutesNoDefault
	}
}

// NO_GATEWAY names either the physical uplink or the VLAN interface.
func legacyGatewayOptOut(value Config, noGateway string) bool {
	names := strings.Fields(noGateway)

	return slices.Contains(names, value.WAN.Interface) || slices.Contains(names, value.Target())
}

// /bin/sh keeps a single-quoted value literal, escapes included.
func decodeLegacyValue(key, raw string) (string, error) {
	if quotedLegacyValue(raw, '\'') {
		return raw[1 : len(raw)-1], nil
	}
	if !quotedLegacyValue(raw, '"') {
		return raw, nil
	}
	decoded, err := strconv.Unquote(raw)
	if err != nil {
		return "", fmt.Errorf("parse %s: %w", key, err)
	}

	return decoded, nil
}

func quotedLegacyValue(raw string, quote byte) bool {
	return len(raw) >= 2 && raw[0] == quote && raw[len(raw)-1] == quote
}

func fallback(value, defaultValue string) string {
	if value != "" {
		return value
	}

	return defaultValue
}

func normalizeLegacyPrefixes(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		if address, err := netip.ParseAddr(value); err == nil && address.Is4() {
			value = netip.PrefixFrom(address, hostPrefixBits).String()
		}
		result = append(result, value)
	}

	return result
}

func mergePrefixes(groups ...[]string) []string {
	seen := make(map[string]bool)
	var result []string
	for _, values := range groups {
		for _, value := range values {
			if !seen[value] {
				seen[value] = true
				result = append(result, value)
			}
		}
	}

	return result
}
