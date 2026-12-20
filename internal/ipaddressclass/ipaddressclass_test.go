package ipaddressclass

import (
	"net/netip"
	"testing"
)

var expectedClassForAddressInsideAndAroundEveryRegistryBlock = []struct {
	address string
	want    Class
}{
	{"0.0.0.0", UnspecifiedOrThisNetwork},
	{"0.255.255.255", UnspecifiedOrThisNetwork},
	{"10.0.0.1", PrivateNetwork},
	{"100.63.255.255", GloballyReachableUnicast},
	{"100.64.0.0", CarrierGradeNATSharedAddressSpace},
	{"100.127.255.255", CarrierGradeNATSharedAddressSpace},
	{"100.128.0.0", GloballyReachableUnicast},
	{"127.0.0.1", Loopback},
	{"169.254.7.7", LinkLocalUnicast},
	{"172.15.255.255", GloballyReachableUnicast},
	{"172.16.0.1", PrivateNetwork},
	{"172.31.255.255", PrivateNetwork},
	{"172.32.0.0", GloballyReachableUnicast},
	{"192.0.0.8", OtherSpecialPurposeNotGloballyReachable},
	{"192.0.0.9", GloballyReachableUnicast},
	{"192.0.0.10", GloballyReachableUnicast},
	{"192.0.0.170", OtherSpecialPurposeNotGloballyReachable},
	{"192.0.2.1", OtherSpecialPurposeNotGloballyReachable},
	{"192.88.99.1", OtherSpecialPurposeNotGloballyReachable},
	{"192.168.1.1", PrivateNetwork},
	{"198.18.0.1", OtherSpecialPurposeNotGloballyReachable},
	{"198.19.255.255", OtherSpecialPurposeNotGloballyReachable},
	{"198.20.0.0", GloballyReachableUnicast},
	{"198.51.100.2", OtherSpecialPurposeNotGloballyReachable},
	{"203.0.113.7", OtherSpecialPurposeNotGloballyReachable},
	{"224.0.0.1", Multicast},
	{"239.1.1.1", Multicast},
	{"240.0.0.1", OtherSpecialPurposeNotGloballyReachable},
	{"255.255.255.254", OtherSpecialPurposeNotGloballyReachable},
	{"255.255.255.255", LimitedBroadcast},
	{"11.22.33.44", GloballyReachableUnicast},
	{"195.121.94.212", GloballyReachableUnicast},
	{"::", UnspecifiedOrThisNetwork},
	{"::1", Loopback},
	{"::ffff:195.121.94.212", OtherSpecialPurposeNotGloballyReachable},
	{"64:ff9b::c079:5ed4", OtherSpecialPurposeNotGloballyReachable},
	{"64:ff9b:1::1", OtherSpecialPurposeNotGloballyReachable},
	{"100::1", OtherSpecialPurposeNotGloballyReachable},
	{"2001::1", OtherSpecialPurposeNotGloballyReachable},
	{"2001:1::1", GloballyReachableUnicast},
	{"2001:1::2", GloballyReachableUnicast},
	{"2001:1::3", GloballyReachableUnicast},
	{"2001:1::4", OtherSpecialPurposeNotGloballyReachable},
	{"2001:2::1", OtherSpecialPurposeNotGloballyReachable},
	{"2001:3::1", GloballyReachableUnicast},
	{"2001:4:112::1", GloballyReachableUnicast},
	{"2001:4:113::1", OtherSpecialPurposeNotGloballyReachable},
	{"2001:10::1", OtherSpecialPurposeNotGloballyReachable},
	{"2001:20::1", GloballyReachableUnicast},
	{"2001:30::1", GloballyReachableUnicast},
	{"2001:1ff::1", OtherSpecialPurposeNotGloballyReachable},
	{"2001:200::1", GloballyReachableUnicast},
	{"2001:db8::1", OtherSpecialPurposeNotGloballyReachable},
	{"3fff::1", OtherSpecialPurposeNotGloballyReachable},
	{"5f00::1", OtherSpecialPurposeNotGloballyReachable},
	{"fc00::1", PrivateNetwork},
	{"fd00::1", PrivateNetwork},
	{"fe80::1", LinkLocalUnicast},
	{"fe80::1%eth8", LinkLocalUnicast},
	{"ff02::1", Multicast},
	{"2a02:a440::1", GloballyReachableUnicast},
}

func TestClassifySortsEveryRegistryBlockIntoItsClass(t *testing.T) {
	t.Parallel()
	for _, testCase := range expectedClassForAddressInsideAndAroundEveryRegistryBlock {
		t.Run(testCase.address, func(t *testing.T) {
			t.Parallel()
			if got := Classify(netip.MustParseAddr(testCase.address)); got != testCase.want {
				t.Fatalf("Classify(%s) = %d, want %d", testCase.address, got, testCase.want)
			}
		})
	}
}

func TestClassifyRejectsTheZeroAddress(t *testing.T) {
	t.Parallel()
	if got := Classify(netip.Addr{}); got != InvalidAddress {
		t.Fatalf("Classify(zero) = %d, want %d", got, InvalidAddress)
	}
}

func TestIsGloballyReachableUnicastExcludesCarrierGradeNATSharedAddressSpace(t *testing.T) {
	t.Parallel()
	for address, want := range map[string]bool{
		"195.121.94.212": true,
		"2a02:a440::1":   true,
		"100.64.3.9":     false,
		"10.0.0.1":       false,
		"192.0.2.1":      false,
		"fd00::1":        false,
	} {
		if got := IsGloballyReachableUnicast(netip.MustParseAddr(address)); got != want {
			t.Errorf("IsGloballyReachableUnicast(%s) = %t, want %t", address, got, want)
		}
	}
}
