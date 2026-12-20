// Package ipaddressclass sorts IP addresses into the classes of the IANA IPv4
// and IPv6 Special-Purpose Address Registries (RFC 6890 and its updates).
package ipaddressclass

import "net/netip"

// Class is the registry class of one address.
type Class uint8

const (
	// InvalidAddress is the zero netip.Addr.
	InvalidAddress Class = iota
	// GloballyReachableUnicast is every unicast address outside the
	// special-purpose blocks, plus the registry entries marked globally reachable.
	GloballyReachableUnicast
	// UnspecifiedOrThisNetwork is 0.0.0.0/8 and ::/128.
	UnspecifiedOrThisNetwork
	// Loopback is 127.0.0.0/8 and ::1/128.
	Loopback
	// PrivateNetwork is RFC 1918 IPv4 space and fc00::/7 unique local IPv6 space.
	PrivateNetwork
	// CarrierGradeNATSharedAddressSpace is 100.64.0.0/10 (RFC 6598).
	CarrierGradeNATSharedAddressSpace
	// LinkLocalUnicast is 169.254.0.0/16 and fe80::/10.
	LinkLocalUnicast
	// Multicast is 224.0.0.0/4 and ff00::/8.
	Multicast
	// LimitedBroadcast is 255.255.255.255.
	LimitedBroadcast
	// OtherSpecialPurposeNotGloballyReachable is every other registry block
	// marked not globally reachable: documentation, benchmarking, reserved,
	// protocol assignments, translation and discard prefixes.
	OtherSpecialPurposeNotGloballyReachable
)

type classifiedPrefix struct {
	prefix netip.Prefix
	class  Class
}

var classifiedPrefixesMostSpecificFirst = []classifiedPrefix{
	{netip.MustParsePrefix("192.0.0.9/32"), GloballyReachableUnicast},
	{netip.MustParsePrefix("192.0.0.10/32"), GloballyReachableUnicast},
	{netip.MustParsePrefix("0.0.0.0/8"), UnspecifiedOrThisNetwork},
	{netip.MustParsePrefix("10.0.0.0/8"), PrivateNetwork},
	{netip.MustParsePrefix("100.64.0.0/10"), CarrierGradeNATSharedAddressSpace},
	{netip.MustParsePrefix("127.0.0.0/8"), Loopback},
	{netip.MustParsePrefix("169.254.0.0/16"), LinkLocalUnicast},
	{netip.MustParsePrefix("172.16.0.0/12"), PrivateNetwork},
	{netip.MustParsePrefix("192.0.0.0/24"), OtherSpecialPurposeNotGloballyReachable},
	{netip.MustParsePrefix("192.0.2.0/24"), OtherSpecialPurposeNotGloballyReachable},
	{netip.MustParsePrefix("192.88.99.0/24"), OtherSpecialPurposeNotGloballyReachable},
	{netip.MustParsePrefix("192.168.0.0/16"), PrivateNetwork},
	{netip.MustParsePrefix("198.18.0.0/15"), OtherSpecialPurposeNotGloballyReachable},
	{netip.MustParsePrefix("198.51.100.0/24"), OtherSpecialPurposeNotGloballyReachable},
	{netip.MustParsePrefix("203.0.113.0/24"), OtherSpecialPurposeNotGloballyReachable},
	{netip.MustParsePrefix("224.0.0.0/4"), Multicast},
	{netip.MustParsePrefix("255.255.255.255/32"), LimitedBroadcast},
	{netip.MustParsePrefix("240.0.0.0/4"), OtherSpecialPurposeNotGloballyReachable},
	{netip.MustParsePrefix("::/128"), UnspecifiedOrThisNetwork},
	{netip.MustParsePrefix("::1/128"), Loopback},
	{netip.MustParsePrefix("::ffff:0:0/96"), OtherSpecialPurposeNotGloballyReachable},
	{netip.MustParsePrefix("64:ff9b::/96"), OtherSpecialPurposeNotGloballyReachable},
	{netip.MustParsePrefix("64:ff9b:1::/48"), OtherSpecialPurposeNotGloballyReachable},
	{netip.MustParsePrefix("100::/64"), OtherSpecialPurposeNotGloballyReachable},
	{netip.MustParsePrefix("2001:1::1/128"), GloballyReachableUnicast},
	{netip.MustParsePrefix("2001:1::2/128"), GloballyReachableUnicast},
	{netip.MustParsePrefix("2001:1::3/128"), GloballyReachableUnicast},
	{netip.MustParsePrefix("2001:3::/32"), GloballyReachableUnicast},
	{netip.MustParsePrefix("2001:4:112::/48"), GloballyReachableUnicast},
	{netip.MustParsePrefix("2001:20::/28"), GloballyReachableUnicast},
	{netip.MustParsePrefix("2001:30::/28"), GloballyReachableUnicast},
	{netip.MustParsePrefix("2001::/23"), OtherSpecialPurposeNotGloballyReachable},
	{netip.MustParsePrefix("2001:db8::/32"), OtherSpecialPurposeNotGloballyReachable},
	{netip.MustParsePrefix("3fff::/20"), OtherSpecialPurposeNotGloballyReachable},
	{netip.MustParsePrefix("5f00::/16"), OtherSpecialPurposeNotGloballyReachable},
	{netip.MustParsePrefix("fc00::/7"), PrivateNetwork},
	{netip.MustParsePrefix("fe80::/10"), LinkLocalUnicast},
	{netip.MustParsePrefix("ff00::/8"), Multicast},
}

// Classify returns the registry class of address. An IPv6 zone is ignored.
// An IPv4-mapped IPv6 address is OtherSpecialPurposeNotGloballyReachable.
// Callers that mean the embedded IPv4 address unmap it first.
func Classify(address netip.Addr) Class {
	if !address.IsValid() {
		return InvalidAddress
	}
	address = address.WithZone("")
	for _, entry := range classifiedPrefixesMostSpecificFirst {
		if entry.prefix.Contains(address) {
			return entry.class
		}
	}

	return GloballyReachableUnicast
}

// IsGloballyReachableUnicast reports whether Classify puts address in
// GloballyReachableUnicast. RFC 6598 shared address space is outside it.
func IsGloballyReachableUnicast(address netip.Addr) bool {
	return Classify(address) == GloballyReachableUnicast
}
