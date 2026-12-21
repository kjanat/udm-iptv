package service

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/kjanat/udm-iptv/internal/mroute"
)

func TestProxyHealthRequiresEveryInterfaceAndFamily(t *testing.T) {
	for _, test := range []struct {
		name  string
		state ProxyInterfaces
		want  string
	}{
		{"idle-complete", ProxyInterfaces{IPv4: mroute.Interfaces{Names: []string{"iptv", "br0", "br2"}}}, ""},
		{"live-partial-proxy", ProxyInterfaces{IPv4: mroute.Interfaces{Names: []string{"iptv", "br0"}}}, "IPv4: multicast interface not registered: br2"},
		{"missing-upstream", ProxyInterfaces{IPv4: mroute.Interfaces{Names: []string{"br0", "br2"}}}, "iptv"},
		{"unreadable", ProxyInterfaces{IPv4: mroute.Interfaces{Error: "permission denied"}}, "permission denied"},
		{"IPv6-partial", ProxyInterfaces{IPv4: mroute.Interfaces{Names: []string{"iptv", "br0", "br2"}}, IPv6: &mroute.Interfaces{Names: []string{"iptv", "br0"}}}, "IPv6: multicast interface not registered: br2"},
		{"stale-config", ProxyInterfaces{IPv4: mroute.Interfaces{Names: []string{"iptv", "br0", "br2"}}, ConfigError: "not applied"}, "not applied"},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.state.Expected = []string{"iptv", "br0", "br2"}
			err := test.state.Check()
			if test.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Check = %v, want %q", err, test.want)
			}
		})
	}
}

func TestProxyInterfaceRegistrationLossNeedsReadableEvidence(t *testing.T) {
	t.Parallel()
	complete := mroute.Interfaces{Names: []string{"iptv", "br0", "br2"}}
	for _, test := range []struct {
		name  string
		state ProxyInterfaces
		lost  bool
	}{
		{"IPv4 interface missing", ProxyInterfaces{IPv4: mroute.Interfaces{Names: []string{"iptv", "br0"}}}, true},
		{"IPv6 interface missing", ProxyInterfaces{IPv4: complete, IPv6: &mroute.Interfaces{Names: []string{"iptv"}}}, true},
		{"running configuration differs", ProxyInterfaces{IPv4: complete, ConfigError: "restart to apply settings"}, true},
		{"IPv4 table unreadable", ProxyInterfaces{IPv4: mroute.Interfaces{Error: "read net/ip_mr_vif: permission denied"}}, false},
		{"IPv6 table unreadable", ProxyInterfaces{IPv4: complete, IPv6: &mroute.Interfaces{Error: "read net/ip6_mr_vif: header"}}, false},
		{"running configuration unreadable", ProxyInterfaces{IPv4: complete, ConfigUnreadable: "read /run/udm-iptv/proxy.conf: no such file or directory"}, false},
		{"unreadable table beside a missing interface", ProxyInterfaces{IPv4: mroute.Interfaces{Error: "busy"}, IPv6: &mroute.Interfaces{Names: []string{"iptv"}}}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			test.state.Expected = []string{"iptv", "br0", "br2"}
			err := test.state.Check()
			if err == nil {
				t.Fatal("Check passed an incomplete inspection")
			}
			if got := proxyInterfaceRegistrationLost(err); got != test.lost {
				t.Fatalf("proxyInterfaceRegistrationLost(%v) = %t, want %t", err, got, test.lost)
			}
			if got := proxyInterfaceEvidenceUnreadable(err); got == test.lost {
				t.Fatalf("proxyInterfaceEvidenceUnreadable(%v) = %t, want %t", err, got, !test.lost)
			}
		})
	}
}

func TestProxyInterfaceEvidenceUnreadableExcludesFailuresOutsideTheProxyInterfaceInspection(t *testing.T) {
	t.Parallel()
	if proxyInterfaceEvidenceUnreadable(errDBusUnavailable) {
		t.Fatalf("%v counted as an unreadable proxy interface table or configuration", errDBusUnavailable)
	}
}

func TestDownstreamRequiresUpAndIPv4(t *testing.T) {
	for _, test := range []struct {
		name      string
		flags     net.Flags
		addresses []net.Addr
		want      string
	}{
		{"down", 0, []net.Addr{&net.IPNet{IP: net.ParseIP("192.0.2.1"), Mask: net.CIDRMask(24, 32)}}, "down"},
		{"no-address", net.FlagUp, nil, "no IPv4"},
		{"IPv6-only", net.FlagUp, []net.Addr{&net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)}}, "no IPv4"},
		{"ready", net.FlagUp, []net.Addr{&net.IPNet{IP: net.ParseIP("192.0.2.1"), Mask: net.CIDRMask(24, 32)}}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := checkDownstreamAddresses("br2", test.flags, test.addresses)
			if test.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got %v, want %s", err, test.want)
			}
		})
	}
}

func TestProxyRegistrationWaitsForReadiness(t *testing.T) {
	calls := 0
	err := waitProxyCheck(t.Context(), time.Second, func() error {
		calls++
		if calls == 1 {
			return errDownstreamNotReady
		}
		return nil
	})
	if err != nil || calls != 2 {
		t.Fatalf("calls=%d error=%v", calls, err)
	}
	err = waitProxyCheck(t.Context(), time.Millisecond, func() error { return errDownstreamNotReady })
	if !errors.Is(err, errDownstreamNotReady) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lost failure reason: %v", err)
	}
}

func TestProxyConfigurationComparisonSkipsUnrelatedInterfaces(t *testing.T) {
	t.Parallel()
	running := "quickleave\nphyint iptv upstream ratelimit 0 threshold 1\n  altnet 213.75.0.0/16\nphyint br0 downstream ratelimit 0 threshold 1\nphyint eth0 disabled\n"
	for _, test := range []struct {
		name     string
		expected string
		match    bool
	}{
		{"same inventory", running, true},
		{"interface added", running + "phyint wg0 disabled\n", true},
		{"interface removed", strings.ReplaceAll(running, "phyint eth0 disabled\n", ""), true},
		{"downstream removed", strings.ReplaceAll(running, "phyint br0 downstream ratelimit 0 threshold 1\n", "phyint br0 disabled\n"), false},
		{"downstream added", running + "phyint br2 downstream ratelimit 0 threshold 1\n", false},
		{"quickleave off", strings.ReplaceAll(running, "quickleave\n", ""), false},
		{"source range changed", strings.ReplaceAll(running, "213.75.0.0/16", "217.166.0.0/16"), false},
		{"improxy settings", "igmp enable version 3\nupstream iptv\ndownstream br0\n", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := proxyConfigurationsMatch(test.expected, running); got != test.match {
				t.Fatalf("proxyConfigurationsMatch = %v, want %v", got, test.match)
			}
		})
	}
}
