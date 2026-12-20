package network

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/coreos/go-iptables/iptables"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kjanat/udm-iptv/internal/config"
)

const routeProtocolDHCP = 16

const (
	// ipv4HostBits is the /32 prefix length for a single IPv4 host address.
	ipv4HostBits = 32
	// dhcpBaseMetric keeps DHCP-derived routes below manually configured ones.
	dhcpBaseMetric = 200
)

// linkAlias marks the links this program creates.
const linkAlias = "udm-iptv"

var (
	errInterfaceNotVLAN        = errors.New("interface already exists and is not a VLAN")
	errForeignVLAN             = errors.New("interface already exists, has no udm-iptv ownership marker; choose an unused VLAN interface name or explicitly migrate the existing interface")
	errInvalidRouteMetric      = errors.New("invalid route metric")
	errMissingDHCPInterface    = errors.New("udhcpc did not provide an interface")
	errLeaseAddressNotIPv4     = errors.New("DHCP lease address must be IPv4")
	errBroadcastNotIPv4        = errors.New("DHCP broadcast address must be IPv4")
	errInvalidClasslessRoutes  = errors.New("invalid RFC3442 classless route option")
	errNegativeRouteMetric     = errors.New("DHCP route metric must not be negative")
	errRouteDestinationNotIPv4 = errors.New("DHCP route destination must be IPv4")
	errInvalidRouteGateway     = errors.New("invalid IPv4 route gateway")
	errInvalidSubnetMask       = errors.New("invalid subnet mask")
)

// Target returns the interface IPTV traffic flows through: the VLAN
// sub-interface when tagged, otherwise the WAN interface itself.
func Target(value config.Config) string {
	return value.Target()
}

// EnsureLink brings up the WAN interface, creating the VLAN sub-interface when tagged.
func EnsureLink(value config.Config, vlanCreationIntentPath string) (netlink.Link, error) {
	parent, err := netlink.LinkByName(value.WAN.Interface)
	if err != nil {
		return nil, fmt.Errorf("find WAN interface %s: %w", value.WAN.Interface, err)
	}
	if err := netlink.LinkSetUp(parent); err != nil {
		return nil, fmt.Errorf("bring up WAN interface %s: %w", value.WAN.Interface, err)
	}
	if value.WAN.VLAN == 0 {
		return parent, nil
	}

	return ensureVLAN(value, parent, vlanCreationIntentPath)
}

type vlanLinkOperations struct {
	findLinkByName      func(string) (netlink.Link, error)
	findLinkByIndex     func(int) (netlink.Link, error)
	addLink             func(netlink.Link) error
	deleteLink          func(netlink.Link) error
	setLinkAlias        func(netlink.Link, string) error
	setLinkHardwareAddr func(netlink.Link, net.HardwareAddr) error
	setLinkUp           func(netlink.Link) error
}

func systemVLANLinkOperations() vlanLinkOperations {
	return vlanLinkOperations{
		findLinkByName: netlink.LinkByName, findLinkByIndex: netlink.LinkByIndex,
		addLink: netlink.LinkAdd, deleteLink: netlink.LinkDel,
		setLinkAlias: netlink.LinkSetAlias, setLinkHardwareAddr: netlink.LinkSetHardwareAddr, setLinkUp: netlink.LinkSetUp,
	}
}

func ensureVLAN(value config.Config, parent netlink.Link, vlanCreationIntentPath string) (netlink.Link, error) {
	return ensureVLANWithOperations(value, parent, vlanCreationIntentPath, systemVLANLinkOperations())
}

func ensureVLANWithOperations(value config.Config, parent netlink.Link, vlanCreationIntentPath string, ops vlanLinkOperations) (netlink.Link, error) {
	persisted, err := loadVLANCreationIntent(vlanCreationIntentPath)
	if err != nil {
		return nil, err
	}
	if err := removeManagedVLAN(value, persisted, ops); err != nil {
		return nil, err
	}
	attributes := netlink.NewLinkAttrs()
	attributes.Name = value.WAN.VLANInterface
	attributes.ParentIndex = parent.Attrs().Index
	vlan := &netlink.Vlan{LinkAttrs: attributes, VlanId: value.WAN.VLAN}
	intent := vlanCreationIntent{Name: attributes.Name, ParentIndex: attributes.ParentIndex, VLANID: vlan.VlanId}
	if err := saveVLANCreationIntent(vlanCreationIntentPath, intent); err != nil {
		return nil, err
	}
	if err := ops.addLink(vlan); err != nil {
		return nil, errors.Join(fmt.Errorf("create VLAN interface: %w", err), removeVLANCreationIntent(vlanCreationIntentPath))
	}
	intent.LinkIndex = vlan.Attrs().Index
	if err := saveVLANCreationIntent(vlanCreationIntentPath, intent); err != nil {
		return nil, errors.Join(err, deleteCreatedVLANAndItsCreationIntent(vlan, vlanCreationIntentPath, ops))
	}
	if err := startVLAN(vlan, value.WAN.VLANMAC, ops); err != nil {
		return nil, errors.Join(err, deleteCreatedVLANAndItsCreationIntent(vlan, vlanCreationIntentPath, ops))
	}
	// netlink.LinkSetAlias changes the kernel link and leaves the Alias field of its argument empty.
	created, err := ops.findLinkByIndex(vlan.Attrs().Index)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("read back VLAN interface %s: %w", vlan.Attrs().Name, err), deleteCreatedVLANAndItsCreationIntent(vlan, vlanCreationIntentPath, ops))
	}
	if err := removeVLANCreationIntent(vlanCreationIntentPath); err != nil {
		return nil, errors.Join(err, deleteCreatedVLANAndItsCreationIntent(vlan, vlanCreationIntentPath, ops))
	}

	return created, nil
}

// RemoveLink deletes the VLAN sub-interface when it is still the one this run created.
func RemoveLink(value config.Config, created netlink.Link) error {
	if value.WAN.VLAN == 0 {
		return nil
	}
	name := value.WAN.VLANInterface
	link, err := netlink.LinkByName(name)
	if err != nil {
		if _, ok := errors.AsType[netlink.LinkNotFoundError](err); ok {
			return nil
		}

		return fmt.Errorf("inspect VLAN interface %s: %w", name, err)
	}
	if !owned(link) || link.Attrs().Index != created.Attrs().Index {
		return nil
	}
	if err := netlink.LinkDel(link); err != nil {
		return fmt.Errorf("remove VLAN interface %s: %w", name, err)
	}

	return nil
}

func removeManagedVLAN(value config.Config, persisted persistedVLANCreationIntent, ops vlanLinkOperations) error {
	name := value.WAN.VLANInterface
	existing, err := ops.findLinkByName(name)
	if err != nil {
		if _, ok := errors.AsType[netlink.LinkNotFoundError](err); !ok {
			return fmt.Errorf("inspect VLAN interface %s: %w", name, err)
		}

		return nil
	}
	vlan, ok := existing.(*netlink.Vlan)
	if !ok {
		return fmt.Errorf("%w: %s", errInterfaceNotVLAN, name)
	}
	if !managedVLAN(vlan) && !persisted.describesVLAN(vlan) {
		parent := fmt.Sprintf("link index %d", vlan.Attrs().ParentIndex)
		if link, err := ops.findLinkByIndex(vlan.Attrs().ParentIndex); err == nil {
			parent = link.Attrs().Name
		}
		return fmt.Errorf("%w: %s is VLAN %d on %s; configured VLAN %d on %s; verify wan.interface and wan.vlanInterface before restarting", errForeignVLAN, name, vlan.VlanId, parent, value.WAN.VLAN, value.WAN.Interface)
	}
	if err := ops.deleteLink(existing); err != nil {
		return fmt.Errorf("replace managed VLAN interface %s: %w", name, err)
	}

	return nil
}

// managedVLAN requires explicit ownership. Matching a configured parent and ID
// also matches interfaces created by firmware or another administrator.
func managedVLAN(vlan *netlink.Vlan) bool {
	return owned(vlan)
}

// owned reports whether this program created link. Addresses on a borrowed
// interface belong to whoever put them there, so cleanup is limited to
// owned links.
func owned(link netlink.Link) bool {
	return link.Attrs().Alias == linkAlias
}

// The kernel ignores IFLA_IFALIAS in the request that creates a link.
func startVLAN(vlan netlink.Link, address string, ops vlanLinkOperations) error {
	if err := ops.setLinkAlias(vlan, linkAlias); err != nil {
		return fmt.Errorf("mark VLAN interface %s: %w", vlan.Attrs().Name, err)
	}
	if err := applyMAC(vlan, address, ops); err != nil {
		return err
	}
	if err := ops.setLinkUp(vlan); err != nil {
		return fmt.Errorf("bring up VLAN interface %s: %w", vlan.Attrs().Name, err)
	}

	return nil
}

func applyMAC(link netlink.Link, address string, ops vlanLinkOperations) error {
	if address == "" {
		return nil
	}
	mac, err := net.ParseMAC(address)
	if err != nil {
		return fmt.Errorf("parse VLAN MAC: %w", err)
	}
	if err := ops.setLinkHardwareAddr(link, mac); err != nil {
		return fmt.Errorf("set VLAN MAC %s: %w", address, err)
	}

	return nil
}

// natTable is the iptables NAT table, narrowed to what NAT reconciliation uses.
type natTable interface {
	ListWithCounters(table, chain string) ([]string, error)
	Delete(table, chain string, rulespec ...string) error
	AppendUnique(table, chain string, rulespec ...string) error
}

const (
	natTableName = "nat"
	natChain     = "POSTROUTING"
	natComment   = "udm-iptv"
)

func openNATTable() (natTable, error) {
	table, err := iptables.NewWithProtocol(iptables.ProtocolIPv4)
	if err != nil {
		return nil, fmt.Errorf("open the iptables NAT table: %w", err)
	}

	return table, nil
}

func natRule(destination, target string) []string {
	return []string{"-d", destination, "-o", target, "-m", "comment", "--comment", natComment, "-j", "MASQUERADE"}
}

// EnsureNAT reconciles this program's MASQUERADE rules on the IPTV interface
// with the configured destinations. Unmarked rules retain their original owner.
// It returns the rules it removed, with the counters iptables discards with them.
func EnsureNAT(value config.Config) ([]NATRule, error) {
	table, err := openNATTable()
	if err != nil {
		return nil, err
	}

	return reconcileNAT(table, value)
}

func reconcileNAT(table natTable, value config.Config) ([]NATRule, error) {
	target := Target(value)
	wanted := map[string]bool{}
	for _, destination := range value.WAN.NATDestinations {
		wanted[canonicalPrefix(destination)] = true
	}
	rules, err := masqueradeRules(table, target)
	if err != nil {
		return nil, err
	}
	var removed []NATRule
	for _, rule := range rules {
		if !rule.Managed || wanted[rule.Destination] {
			continue
		}
		if err := table.Delete(natTableName, natChain, rule.spec...); err != nil {
			return removed, fmt.Errorf("remove NAT rule for %s: %w", rule.Destination, err)
		}
		removed = append(removed, rule.NATRule)
	}
	for _, destination := range value.WAN.NATDestinations {
		if err := table.AppendUnique(natTableName, natChain, natRule(destination, target)...); err != nil {
			return removed, fmt.Errorf("add NAT rule for %s: %w", destination, err)
		}
	}

	return removed, nil
}

// RemoveNAT removes this program's MASQUERADE rules on the IPTV interface and
// returns the removed rules with their counters.
func RemoveNAT(value config.Config) ([]NATRule, error) {
	table, err := openNATTable()
	if err != nil {
		return nil, err
	}

	return removeNAT(table, value)
}

func removeNAT(table natTable, value config.Config) ([]NATRule, error) {
	rules, err := masqueradeRules(table, Target(value))
	if err != nil {
		return nil, err
	}
	var removed []NATRule
	var joined error
	for _, rule := range rules {
		if !rule.Managed {
			continue
		}
		if err := table.Delete(natTableName, natChain, rule.spec...); err != nil {
			joined = errors.Join(joined, fmt.Errorf("remove NAT rule for %s: %w", rule.Destination, err))

			continue
		}
		removed = append(removed, rule.NATRule)
	}

	return removed, joined
}

// NATRule is one MASQUERADE rule on the IPTV interface with the counters
// iptables keeps for it. A managed rule carries this program's comment.
type NATRule struct {
	Destination string `json:"destination"`
	Managed     bool   `json:"managed"`
	Packets     uint64 `json:"packets"`
	Bytes       uint64 `json:"bytes"`
}

// Owner names who put the rule there.
func (rule NATRule) Owner() string {
	if rule.Managed {
		return "managed"
	}

	return "unmanaged"
}

func (rule NATRule) String() string {
	return fmt.Sprintf("%s %s: %d packets, %d bytes", rule.Owner(), rule.Destination, rule.Packets, rule.Bytes)
}

// ListNAT lists the MASQUERADE rules on value's IPTV interface with their counters.
func ListNAT(value config.Config) ([]NATRule, error) {
	table, err := openNATTable()
	if err != nil {
		return nil, err
	}
	rules, err := masqueradeRules(table, Target(value))
	if err != nil {
		return nil, err
	}
	result := make([]NATRule, 0, len(rules))
	for _, rule := range rules {
		result = append(result, rule.NATRule)
	}

	return result, nil
}

type masqueradeRule struct {
	NATRule

	spec []string
}

// masqueradeRules lists the POSTROUTING MASQUERADE rules that leave through
// target, as iptables -v -S prints them, so each can be deleted by its own spec.
func masqueradeRules(table natTable, target string) ([]masqueradeRule, error) {
	listed, err := table.ListWithCounters(natTableName, natChain)
	if err != nil {
		return nil, fmt.Errorf("list NAT rules: %w", err)
	}
	var rules []masqueradeRule
	for _, line := range listed {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "-A" || fields[1] != natChain {
			continue
		}
		spec, packets, bytes := splitCounters(fields[2:])
		normalizeNATComment(spec)
		if !hasOption(spec, "-j", "MASQUERADE") || !hasOption(spec, "-o", target) {
			continue
		}
		rules = append(rules, masqueradeRule{
			Destination: natDestination(spec), Managed: hasOption(spec, "--comment", natComment), Packets: packets, Bytes: bytes,
			spec: spec,
		})
	}

	return rules, nil
}

// iptables may quote its comment in -S output; command arguments must carry
// the actual comment, without those presentation quotes. Leave other comments
// untouched rather than interpreting a partial or space-containing token.
func normalizeNATComment(spec []string) {
	for index := 0; index+1 < len(spec); index++ {
		if spec[index] == "--comment" && spec[index+1] == strconv.Quote(natComment) {
			spec[index+1] = natComment
		}
	}
}

// iptables -v -S adds "-c <packets> <bytes>" to each rule, which -D refuses.
func splitCounters(spec []string) ([]string, uint64, uint64) {
	for index := 0; index+2 < len(spec); index++ {
		if spec[index] != "-c" {
			continue
		}
		packets, err := strconv.ParseUint(spec[index+1], 10, 64)
		if err != nil {
			break
		}
		bytes, err := strconv.ParseUint(spec[index+2], 10, 64)
		if err != nil {
			break
		}

		return slices.Concat(spec[:index], spec[index+3:]), packets, bytes
	}

	return spec, 0, 0
}

// iptables -S leaves out -d for a rule that matches every destination.
func natDestination(spec []string) string {
	destination := optionValue(spec, "-d")
	if destination == "" {
		destination = defaultRouteDestination
	}

	return canonicalPrefix(destination)
}

func canonicalPrefix(value string) string {
	prefix, err := netip.ParsePrefix(value)
	if err != nil {
		return value
	}

	return prefix.Masked().String()
}

func hasOption(spec []string, flag, value string) bool {
	return optionValue(spec, flag) == value
}

func optionValue(spec []string, flag string) string {
	for i := 0; i+1 < len(spec); i++ {
		if spec[i] == flag {
			return spec[i+1]
		}
	}

	return ""
}

var errNoEgressAddress = errors.New("the kernel has no source address for internet traffic")

// routeProbeAddress is in TEST-NET-1 (RFC 5737), so the lookup selects the
// default route without naming a real host.
const routeProbeAddress = "192.0.2.1"

// EgressAddress is the source address the kernel selects for traffic to the
// internet, read from its route lookup without sending anything.
func EgressAddress() (netip.Addr, error) {
	routes, err := netlink.RouteGet(net.ParseIP(routeProbeAddress))
	if err != nil {
		return netip.Addr{}, fmt.Errorf("look up the internet route: %w", err)
	}
	if len(routes) == 0 || routes[0].Src == nil {
		return netip.Addr{}, errNoEgressAddress
	}
	address, ok := netip.AddrFromSlice(routes[0].Src)
	if !ok {
		return netip.Addr{}, errNoEgressAddress
	}

	return address.Unmap(), nil
}

// StaticOwnership lists the configured routes and the static address this
// program added to the uplink. A stop removes only these.
type StaticOwnership struct {
	Routes    []netlink.Route `json:"routes,omitempty"`
	Addresses []netlink.Addr  `json:"addresses,omitempty"`
}

// Claim adds the static address for prefix to ownership.
func (ownership *StaticOwnership) Claim(prefix netip.Prefix) {
	address := *staticAddress(prefix)
	if !slices.ContainsFunc(ownership.Addresses, func(known netlink.Addr) bool { return sameAddress(known, address) }) {
		ownership.Addresses = append(ownership.Addresses, address)
	}
}

// ApplyStatic sets the configured static address and static routes on link
// and adds to ownership the ones it installed. On an owned link it also
// retires any IPv4 address a previous configuration left behind. On a
// borrowed link it retires the address in ownership from a previous
// configuration.
func ApplyStatic(value config.Config, addressing config.Addressing, link netlink.Link, adopt bool, ownership *StaticOwnership) error {
	return applyStatic(value, addressing, link, adopt, ownership, systemOperations())
}

func applyStatic(value config.Config, addressing config.Addressing, link netlink.Link, adopt bool, ownership *StaticOwnership, ops leaseOperations) error {
	if prefix := addressing.Static(); prefix.IsValid() {
		if err := applyStaticAddress(link, staticAddress(prefix), ownership, ops); err != nil {
			return err
		}
	}

	return applyStaticRoutes(value, link, adopt, ownership, ops)
}

// applyStaticAddress adds the address to ownership unless another owner put
// it on the link first.
func applyStaticAddress(link netlink.Link, address *netlink.Addr, ownership *StaticOwnership, ops leaseOperations) error {
	present, err := ops.addresses(link, netlink.FAMILY_V4)
	if err != nil {
		return fmt.Errorf("read assigned addresses: %w", err)
	}
	matches := func(existing netlink.Addr) bool { return sameAddress(existing, *address) }
	recorded := slices.ContainsFunc(ownership.Addresses, matches)
	foreign := slices.ContainsFunc(present, matches) && !recorded
	if err := ops.replaceAddress(link, address); err != nil {
		return fmt.Errorf("apply static address %s: %w", address.IPNet, err)
	}
	if !foreign && !recorded {
		ownership.Addresses = append(ownership.Addresses, *address)
	}
	if _, err := removeOtherAddresses(link, address, Lease{ManagedAddresses: ownership.Addresses}, ops); err != nil {
		return fmt.Errorf("retire the previous static address: %w", err)
	}
	ownership.Addresses = slices.DeleteFunc(ownership.Addresses, func(existing netlink.Addr) bool { return !matches(existing) })

	return nil
}

func staticAddress(prefix netip.Prefix) *netlink.Addr {
	return &netlink.Addr{IPNet: &net.IPNet{
		IP: prefix.Addr().AsSlice(), Mask: net.CIDRMask(prefix.Bits(), ipv4HostBits),
	}}
}

// routeProtocolStatic marks the configured routes this program installs; rt_protos assigns nothing above 192.
const routeProtocolStatic = 200

// StaticRoutesOwnedFile is the state directory entry the daemon writes once
// its configured routes carry routeProtocolStatic.
const StaticRoutesOwnedFile = "static-routes.owned"

// StaticAddressOwnedFile is the state directory entry the daemon writes once
// it lists its static address in static-network.json. Earlier builds left
// that address on an untagged uplink after a stop.
const StaticAddressOwnedFile = "static-address.owned"

// ApplyStaticRoutes installs the configured unicast routes on link, deletes
// the routes in ownership outside the configuration, and lists the configured
// routes in ownership. With adopt set, an unmarked on-link route to a
// configured destination on link is taken over.
func ApplyStaticRoutes(value config.Config, link netlink.Link, adopt bool, ownership *StaticOwnership) error {
	return applyStaticRoutes(value, link, adopt, ownership, systemOperations())
}

// RemoveStatic deletes the routes in ownership and, on a borrowed link, the
// address in ownership.
func RemoveStatic(link netlink.Link, ownership *StaticOwnership) error {
	return removeStatic(link, ownership, systemOperations())
}

var errForeignStaticRoute = errors.New("configured route collides with a route this program did not install; remove that route or drop the destination from the configuration")

func applyStaticRoutes(value config.Config, link netlink.Link, adopt bool, ownership *StaticOwnership, ops leaseOperations) error {
	desired, err := staticRoutes(value, link.Attrs().Index)
	if err != nil {
		return err
	}
	current, err := pruneStaticRoutes(desired, ownership, ops)
	if err != nil {
		return err
	}
	ownership.Routes = slices.Clone(desired)
	for _, route := range desired {
		if err := installStaticRoute(current, route, adopt, ops); err != nil {
			return err
		}
	}

	return nil
}

func installStaticRoute(current []netlink.Route, route netlink.Route, adopt bool, ops leaseOperations) error {
	existing, state := staticRouteState(current, route)
	switch state {
	case routeInstalled:
		return nil
	case routeForeign:
		return fmt.Errorf("%w: %s", errForeignStaticRoute, route.Dst)
	case routeAdoptable:
		if !adopt {
			return fmt.Errorf("%w: %s", errForeignStaticRoute, route.Dst)
		}
		if err := ops.deleteRouteUnlessAlreadyAbsent(&existing); err != nil {
			return fmt.Errorf("retire the unmarked static route %s: %w", route.Dst, err)
		}
	case routeAbsent:
	}
	if err := ops.addRoute(&route); err != nil {
		return fmt.Errorf("apply static route %s: %w", route.Dst, err)
	}

	return nil
}

func removeStatic(link netlink.Link, ownership *StaticOwnership, ops leaseOperations) error {
	if _, err := pruneStaticRoutes(nil, ownership, ops); err != nil {
		return fmt.Errorf("remove the static routes of %s: %w", link.Attrs().Name, err)
	}
	if !owned(link) {
		if _, err := removePreviousAddress(link, nil, Lease{ManagedAddresses: ownership.Addresses}, ops); err != nil {
			return fmt.Errorf("remove the static address of %s: %w", link.Attrs().Name, err)
		}
	}
	ownership.Addresses = nil

	return nil
}

func staticRoutes(value config.Config, linkIndex int) ([]netlink.Route, error) {
	routes := make([]netlink.Route, 0, len(value.WAN.StaticRoutes))
	seen := make(map[netip.Prefix]bool, len(value.WAN.StaticRoutes))
	for _, raw := range value.WAN.StaticRoutes {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, fmt.Errorf("parse static route %s: %w", raw, err)
		}
		prefix = prefix.Masked()
		if seen[prefix] {
			continue
		}
		seen[prefix] = true
		destination := &net.IPNet{IP: prefix.Addr().AsSlice(), Mask: net.CIDRMask(prefix.Bits(), ipv4HostBits)}
		routes = append(routes, netlink.Route{LinkIndex: linkIndex, Dst: destination, Protocol: routeProtocolStatic})
	}

	return routes, nil
}

// pruneStaticRoutes deletes the routes in ownership outside desired, on any
// interface, and returns the routes left in the table. After a failed delete,
// ownership still lists the routes it has yet to delete.
func pruneStaticRoutes(desired []netlink.Route, ownership *StaticOwnership, ops leaseOperations) ([]netlink.Route, error) {
	current, err := ops.routes(netlink.FAMILY_V4, &netlink.Route{Table: unix.RT_TABLE_MAIN}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return nil, fmt.Errorf("read the routing table: %w", err)
	}
	recorded := slices.Clone(ownership.Routes)
	kept := current[:0:0]
	for _, existing := range current {
		if !recordedStaticRoute(existing, recorded) || containsRouteKey(desired, existing) {
			kept = append(kept, existing)
			continue
		}
		if err := ops.deleteRouteUnlessAlreadyAbsent(&existing); err != nil {
			return nil, fmt.Errorf("remove static route %s: %w", existing.Dst, err)
		}
		ownership.Routes = slices.DeleteFunc(ownership.Routes, func(route netlink.Route) bool { return sameRouteKey(route, existing) })
	}
	ownership.Routes = nil

	return kept, nil
}

func recordedStaticRoute(route netlink.Route, recorded []netlink.Route) bool {
	return int(route.Protocol) == routeProtocolStatic && containsRouteKey(recorded, route)
}

func containsRouteKey(routes []netlink.Route, route netlink.Route) bool {
	return slices.ContainsFunc(routes, func(known netlink.Route) bool { return sameRouteKey(known, route) })
}

func sameRouteKey(left, right netlink.Route) bool {
	return leaseRouteKey(left) == leaseRouteKey(right)
}

type routeState int

const (
	routeAbsent routeState = iota
	routeInstalled
	routeAdoptable
	routeForeign
)

// staticRouteState finds the route in current to the same destination at the
// same metric. A route with this program's protocol on the same interface is
// installed. An on-link route on the same interface with the static or boot
// protocol came from an earlier version and is adopted. Any other route
// belongs to another owner. v4 ran `ip route add` without a protocol, and ip
// then sets protocol boot.
func staticRouteState(current []netlink.Route, route netlink.Route) (netlink.Route, routeState) {
	for _, existing := range current {
		if destinationKey(existing) != destinationKey(route) {
			continue
		}
		switch {
		case existing.LinkIndex != route.LinkIndex || len(existing.Gw) != 0:
			return existing, routeForeign
		case int(existing.Protocol) == routeProtocolStatic:
			return existing, routeInstalled
		case existing.Protocol == unix.RTPROT_STATIC || existing.Protocol == unix.RTPROT_BOOT:
			return existing, routeAdoptable
		default:
			return existing, routeForeign
		}
	}

	return netlink.Route{}, routeAbsent
}

func destinationKey(route netlink.Route) string {
	route.LinkIndex = 0

	return leaseRouteKey(route)
}

// ResetLease clears DHCP routes and IPv4 addresses only on an owned link.
// Borrowed links are reconciled by the hook using its recorded lease ownership.
func ResetLease(link netlink.Link) error {
	return resetLease(link, systemOperations())
}

func resetLease(link netlink.Link, ops leaseOperations) error {
	if !owned(link) {
		return nil
	}
	err := flushDHCPRoutes(link.Attrs().Index, ops)
	if err != nil {
		return err
	}

	return flushAddresses(link, ops)
}

// Lease is a udhcpc lease event, as udhcpc reports it through environment variables.
type Lease struct {
	Action       string            `json:"action"`
	Interface    string            `json:"interface"`
	Address      string            `json:"address"`
	Mask         string            `json:"mask"`
	Broadcast    string            `json:"broadcast"`
	Routers      []string          `json:"routers"`
	StaticRoutes []string          `json:"staticRoutes"`
	Metric       int               `json:"metric"`
	Options      map[string]string `json:"options"`
	// ManagedRoutes records only routes this hook successfully installed.
	ManagedRoutes    []netlink.Route `json:"managedRoutes,omitempty"`
	ManagedAddresses []netlink.Addr  `json:"managedAddresses,omitempty"`
}

// LeaseFromEnvironment reads a Lease from the udhcpc hook's environment variables.
func LeaseFromEnvironment(action string) (Lease, error) {
	metric := 0
	if raw := first(os.Getenv("IF_METRIC"), os.Getenv("metric")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			return Lease{}, fmt.Errorf("%w %q", errInvalidRouteMetric, raw)
		}
		metric = parsed
	}
	lease := Lease{
		Action: action, Interface: os.Getenv("interface"), Address: os.Getenv("ip"),
		Mask: os.Getenv("mask"), Broadcast: os.Getenv("broadcast"),
		Routers: strings.Fields(os.Getenv("router")), StaticRoutes: strings.Fields(os.Getenv("staticroutes")), Metric: metric,
		Options: dhcpOptions(os.Environ()),
	}
	if lease.Interface == "" {
		return Lease{}, errMissingDHCPInterface
	}

	return lease, nil
}

// udhcpc exports received options as lower-case variables. The daemon starts
// it with an explicit environment containing no lower-case keys, so inherited
// proxy credentials or unrelated variables cannot become recorded options.
func dhcpOptions(environment []string) map[string]string {
	options := map[string]string{}
	for _, entry := range environment {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" || strings.ToLower(key) != key || key == "interface" {
			continue
		}
		options[key] = value
	}

	return options
}

// ApplyLease reconciles the interface's address and routes with a DHCP lease
// event. previous is the lease the hook recorded before this event, or the
// zero Lease; on a borrowed link its address is the one this program may retire.
func ApplyLease(lease *Lease, previous Lease, routing LeaseRouting) error {
	return applyLeaseChange(lease, previous, routing, systemOperations())
}

const defaultRouteDestination = "0.0.0.0/0"

// LeaseRouting is the configured policy for the routes a lease may install.
type LeaseRouting struct {
	Policy config.RoutePolicy
	// RouterOptionDestinations are the prefixes config.RoutesNATDestinations
	// routes through the lease's Router option.
	RouterOptionDestinations []string
}

func (routing LeaseRouting) routerOptionDestinations() []string {
	if routing.Policy == config.RoutesNATDestinations && len(routing.RouterOptionDestinations) > 0 {
		return routing.RouterOptionDestinations
	}

	return []string{defaultRouteDestination}
}

func systemOperations() leaseOperations {
	return leaseOperations{
		link: netlink.LinkByName, addresses: netlink.AddrList,
		replaceAddress: netlink.AddrReplace, deleteAddress: netlink.AddrDel,
		up: netlink.LinkSetUp, routes: netlink.RouteListFiltered,
		replaceRoute: netlink.RouteReplace, addRoute: netlink.RouteAdd, deleteRoute: netlink.RouteDel,
	}
}

type leaseOperations struct {
	link           func(string) (netlink.Link, error)
	addresses      func(netlink.Link, int) ([]netlink.Addr, error)
	replaceAddress func(netlink.Link, *netlink.Addr) error
	deleteAddress  func(netlink.Link, *netlink.Addr) error
	up             func(netlink.Link) error
	routes         func(int, *netlink.Route, uint64) ([]netlink.Route, error)
	replaceRoute   func(*netlink.Route) error
	addRoute       func(*netlink.Route) error
	deleteRoute    func(*netlink.Route) error
}

// The kernel answers RTM_DELROUTE for an absent route with ESRCH and RTM_DELADDR for an absent address with EADDRNOTAVAIL.
func netlinkDeletionTargetWasAlreadyAbsent(err error) bool {
	return errors.Is(err, unix.ESRCH) || errors.Is(err, unix.EADDRNOTAVAIL)
}

func (ops leaseOperations) deleteRouteUnlessAlreadyAbsent(route *netlink.Route) error {
	if err := ops.deleteRoute(route); err != nil && !netlinkDeletionTargetWasAlreadyAbsent(err) {
		return err
	}

	return nil
}

func (ops leaseOperations) deleteAddressUnlessAlreadyAbsent(link netlink.Link, address *netlink.Addr) (bool, error) {
	err := ops.deleteAddress(link, address)
	switch {
	case err == nil:
		return true, nil
	case netlinkDeletionTargetWasAlreadyAbsent(err):
		return false, nil
	default:
		return false, err
	}
}

func applyLeaseChange(lease *Lease, previous Lease, routing LeaseRouting, ops leaseOperations) error {
	if previous.Interface != lease.Interface {
		previous = Lease{}
	}
	lease.ManagedRoutes = slices.Clone(previous.ManagedRoutes)
	lease.ManagedAddresses = slices.Clone(previous.ManagedAddresses)
	if lease.Action != "deconfig" && lease.Action != "bound" && lease.Action != "renew" {
		return nil
	}
	link, err := ops.link(lease.Interface)
	if err != nil {
		return fmt.Errorf("find DHCP interface: %w", err)
	}
	if lease.Action == "deconfig" {
		return clearLease(link, previous, lease, ops)
	}
	address, prefixLength, err := leaseAddress(*lease)
	if err != nil {
		return err
	}
	// Validate every route before changing the working lease.
	routes, err := leaseRoutes(*lease, link.Attrs().Index, prefixLength, routing)
	if err != nil {
		return fmt.Errorf("validate DHCP routes: %w", err)
	}
	if err := validateBorrowedLease(link, address, routes, previous, ops); err != nil {
		return err
	}
	return installLease(link, address, previous, routes, lease, ops)
}

// clearLease removes the lease's routes and its addresses: every IPv4
// address on an owned link, on a borrowed link only the previous lease's.
func clearLease(link netlink.Link, previous Lease, lease *Lease, ops leaseOperations) error {
	if err := reconcileLeaseRoutes(link, nil, &lease.ManagedRoutes, ops); err != nil {
		return fmt.Errorf("clear DHCP routes: %w", err)
	}
	if _, err := removeOtherAddresses(link, nil, previous, ops); err != nil {
		return fmt.Errorf("clear DHCP addresses: %w", err)
	}

	lease.ManagedAddresses = nil
	return nil
}

func leaseAddress(lease Lease) (*netlink.Addr, int, error) {
	prefixLength, err := maskBits(lease.Mask)
	if err != nil {
		return nil, 0, fmt.Errorf("parse DHCP subnet mask: %w", err)
	}
	address, err := netlink.ParseAddr(fmt.Sprintf("%s/%d", lease.Address, prefixLength))
	if err != nil {
		return nil, 0, fmt.Errorf("parse DHCP address: %w", err)
	}
	if address.IP.To4() == nil {
		return nil, 0, errLeaseAddressNotIPv4
	}
	if lease.Broadcast != "" {
		address.Broadcast = net.ParseIP(lease.Broadcast).To4()
		if address.Broadcast == nil {
			return nil, 0, errBroadcastNotIPv4
		}
	}
	return address, prefixLength, nil
}

func installLease(link netlink.Link, address *netlink.Addr, previous Lease, routes []netlink.Route, lease *Lease, ops leaseOperations) error {
	if err := ops.replaceAddress(link, address); err != nil {
		return fmt.Errorf("apply DHCP address: %w", err)
	}
	if !slices.ContainsFunc(lease.ManagedAddresses, func(known netlink.Addr) bool { return sameAddress(known, *address) }) {
		lease.ManagedAddresses = append(lease.ManagedAddresses, *address)
	}
	if err := ops.up(link); err != nil {
		return fmt.Errorf("bring DHCP interface up: %w", err)
	}
	if err := reconcileLeaseRoutes(link, routes, &lease.ManagedRoutes, ops); err != nil {
		return fmt.Errorf("apply DHCP routes: %w", err)
	}
	removed, err := removeOtherAddresses(link, address, previous, ops)
	if err != nil {
		return fmt.Errorf("retire previous DHCP address: %w", err)
	}
	lease.ManagedAddresses = []netlink.Addr{*address}
	if !removed {
		return nil
	}
	// Removing a primary address can remove secondary addresses and routes.
	if err := ops.replaceAddress(link, address); err != nil {
		return fmt.Errorf("restore DHCP address after cleanup: %w", err)
	}
	if err := reconcileLeaseRoutes(link, routes, &lease.ManagedRoutes, ops); err != nil {
		return fmt.Errorf("restore DHCP routes after cleanup: %w", err)
	}
	return nil
}

// addStaticRoutes adds the RFC3442 classless static routes, preferring a
// host route over the on-link gateway before adding the route itself.
func addStaticRoutes(add func(destination, gateway string, priority int) error, staticRoutes []string, prefixLength, metric int, allowDefault bool) error {
	if len(staticRoutes)%2 != 0 {
		return errInvalidClasslessRoutes
	}
	for index := 0; index < len(staticRoutes); index += 2 {
		if !allowDefault && defaultDestination(staticRoutes[index]) {
			continue
		}
		if prefixLength == ipv4HostBits && staticRoutes[index+1] != "0.0.0.0" {
			if err := add(staticRoutes[index+1]+"/32", "0.0.0.0", metric); err != nil {
				return err
			}
		}
		if err := add(staticRoutes[index], staticRoutes[index+1], metric+index/2); err != nil {
			return err
		}
	}

	return nil
}

// addRouterRoutes adds a route to every destination per advertised router,
// preferring a host route over an off-subnet router before those routes.
func addRouterRoutes(add func(destination, gateway string, priority int) error, routers, destinations []string, prefixLength, metric int) error {
	for routerIndex, gateway := range routers {
		if prefixLength == ipv4HostBits {
			if err := add(gateway+"/32", "0.0.0.0", metric); err != nil {
				return err
			}
		}
		for destinationIndex, destination := range destinations {
			if err := add(destination, gateway, metric+routerIndex*len(destinations)+destinationIndex); err != nil {
				return err
			}
		}
	}

	return nil
}

func leaseRoutes(lease Lease, linkIndex, prefixLength int, routing LeaseRouting) ([]netlink.Route, error) {
	policy := routing.Policy
	if policy == config.RoutesNone {
		return nil, nil
	}
	metric, err := leaseMetric(lease.Metric, linkIndex)
	if err != nil {
		return nil, err
	}
	var routes []netlink.Route
	add := func(destination, gateway string, priority int) error {
		route, err := dhcpRoute(linkIndex, destination, gateway, priority)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(routes, func(known netlink.Route) bool { return leaseRouteIdentity(known) == leaseRouteIdentity(route) }) {
			routes = append(routes, route)
		}

		return nil
	}
	if len(lease.StaticRoutes) > 0 {
		if err := addStaticRoutes(add, lease.StaticRoutes, prefixLength, metric, policy.AllowsDefault()); err != nil {
			return nil, err
		}

		return routes, nil
	}
	if policy.AllowsDefault() {
		if err := addRouterRoutes(add, lease.Routers, routing.routerOptionDestinations(), prefixLength, metric); err != nil {
			return nil, err
		}
	}

	return routes, nil
}

// A lease can carry a default route in RFC3442 option 121 just as it can in
// the Router option, so the policy has to recognise it in both.
func defaultDestination(destination string) bool {
	prefix, err := netip.ParsePrefix(destination)

	return err == nil && prefix.Bits() == 0
}

func leaseMetric(metric, linkIndex int) (int, error) {
	if metric < 0 {
		return 0, errNegativeRouteMetric
	}
	if metric == 0 {
		return dhcpBaseMetric + linkIndex, nil
	}

	return metric, nil
}

func sameAddress(left, right netlink.Addr) bool {
	if left.IP == nil || right.IP == nil || !left.IP.Equal(right.IP) {
		return false
	}
	leftBits, leftSize := left.Mask.Size()
	rightBits, rightSize := right.Mask.Size()

	return leftBits == rightBits && leftSize == rightSize
}

func flushDHCPRoutes(linkIndex int, ops leaseOperations) error {
	routes, err := ops.routes(netlink.FAMILY_V4, &netlink.Route{LinkIndex: linkIndex}, netlink.RT_FILTER_OIF)
	if err != nil {
		return fmt.Errorf("list DHCP routes: %w", err)
	}
	for _, route := range routes {
		if int(route.Protocol) == routeProtocolDHCP {
			err := ops.deleteRouteUnlessAlreadyAbsent(&route)
			if err != nil {
				return fmt.Errorf("remove DHCP route %s: %w", route.Dst, err)
			}
		}
	}

	return nil
}

func flushAddresses(link netlink.Link, ops leaseOperations) error {
	addresses, err := ops.addresses(link, netlink.FAMILY_V4)
	if err != nil {
		return fmt.Errorf("list addresses on %s: %w", link.Attrs().Name, err)
	}
	for _, address := range addresses {
		_, err := ops.deleteAddressUnlessAlreadyAbsent(link, &address)
		if err != nil {
			return fmt.Errorf("remove address %s: %w", address.IPNet, err)
		}
	}

	return nil
}

func dhcpRoute(linkIndex int, destination, gateway string, metric int) (netlink.Route, error) {
	prefix, err := netip.ParsePrefix(destination)
	if err != nil {
		return netlink.Route{}, fmt.Errorf("invalid route destination %q: %w", destination, err)
	}
	if !prefix.Addr().Is4() {
		return netlink.Route{}, errRouteDestinationNotIPv4
	}
	prefix = prefix.Masked()
	route := netlink.Route{
		LinkIndex: linkIndex,
		Dst:       &net.IPNet{IP: prefix.Addr().AsSlice(), Mask: net.CIDRMask(prefix.Bits(), ipv4HostBits)},
		Protocol:  routeProtocolDHCP,
		Priority:  metric,
		Table:     unix.RT_TABLE_MAIN,
		Scope:     netlink.SCOPE_LINK,
	}
	if gateway != "" && gateway != "0.0.0.0" {
		route.Gw = net.ParseIP(gateway).To4()
		if route.Gw == nil {
			return netlink.Route{}, fmt.Errorf("%w %q", errInvalidRouteGateway, gateway)
		}
		route.Scope = netlink.SCOPE_UNIVERSE
	}

	return route, nil
}

func maskBits(mask string) (int, error) {
	if bits, err := strconv.Atoi(mask); err == nil && bits >= 0 && bits <= 32 {
		return bits, nil
	}
	parsed := net.ParseIP(mask)
	if parsed == nil {
		return 0, fmt.Errorf("%w %q", errInvalidSubnetMask, mask)
	}
	ones, bits := net.IPMask(parsed.To4()).Size()
	if bits != 32 || ones < 0 {
		return 0, fmt.Errorf("%w %q", errInvalidSubnetMask, mask)
	}

	return ones, nil
}

func first(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}

	return ""
}
