package service

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vishvananda/netlink"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/filemode"
	"github.com/kjanat/udm-iptv/internal/network"
)

var errInjectedRouteAdd = errors.New("route add failed")

func recordedRoute() netlink.Route {
	return netlink.Route{LinkIndex: 8, Dst: &net.IPNet{IP: net.IPv4(198, 51, 100, 0).To4(), Mask: net.CIDRMask(24, 32)}, Protocol: 200}
}

func TestStaticRecordSurvivesARestartAndLeavesWithTheRoutes(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	record, err := loadStaticRecord(directory)
	if err != nil {
		t.Fatal(err)
	}
	if err := record.change(func(ownership *network.StaticOwnership) error {
		ownership.Routes = []netlink.Route{recordedRoute()}

		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := loadStaticRecord(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.ownership.Routes) != 1 || reloaded.ownership.Routes[0].Dst.String() != "198.51.100.0/24" {
		t.Fatalf("reloaded ownership: %+v", reloaded.ownership)
	}
	if err := reloaded.release(func(ownership *network.StaticOwnership) error {
		ownership.Routes = nil

		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(directory, staticRecordFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an empty ownership file stays on disk: %v", err)
	}
}

func TestStaticRecordKeepsAFailedChange(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	record, err := loadStaticRecord(directory)
	if err != nil {
		t.Fatal(err)
	}
	err = record.change(func(ownership *network.StaticOwnership) error {
		ownership.Routes = []netlink.Route{recordedRoute()}

		return errInjectedRouteAdd
	})
	if !errors.Is(err, errInjectedRouteAdd) {
		t.Fatalf("change error: %v", err)
	}
	reloaded, err := loadStaticRecord(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.ownership.Routes) != 1 {
		t.Fatalf("a failed change lost its ownership: %+v", reloaded.ownership)
	}
}

func TestStaticRecordRefusesChangesAfterRelease(t *testing.T) {
	t.Parallel()
	record, err := loadStaticRecord(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	removals := 0
	remove := func(*network.StaticOwnership) error {
		removals++

		return nil
	}
	if err := record.release(remove); err != nil {
		t.Fatal(err)
	}
	if err := record.release(remove); err != nil || removals != 1 {
		t.Fatalf("second release: %v after %d removals", err, removals)
	}
	err = record.change(func(*network.StaticOwnership) error {
		t.Fatal("a change ran after release")

		return nil
	})
	if !errors.Is(err, errStaticRecordReleased) {
		t.Fatalf("change after release: %v", err)
	}
}

func TestStaticRecordRejectsACorruptFile(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	if err := atomicfile.Write(filepath.Join(directory, staticRecordFile), []byte("{"), filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}
	if _, err := loadStaticRecord(directory); err == nil {
		t.Fatal("a corrupt ownership file loaded")
	}
}

func TestAddressAddedMatchesAnIPv4AddressOnTheLink(t *testing.T) {
	t.Parallel()
	added := netlink.AddrUpdate{NewAddr: true, LinkIndex: 8, LinkAddress: net.IPNet{IP: net.IPv4(192, 0, 2, 50), Mask: net.CIDRMask(24, 32)}}
	if !addressAdded(8, added) {
		t.Fatal("an added IPv4 address was missed")
	}
	for name, update := range map[string]netlink.AddrUpdate{
		"deleted":    {LinkIndex: 8, LinkAddress: added.LinkAddress},
		"other link": {NewAddr: true, LinkIndex: 9, LinkAddress: added.LinkAddress},
		"IPv6":       {NewAddr: true, LinkIndex: 8, LinkAddress: net.IPNet{IP: net.ParseIP("2001:db8::1"), Mask: net.CIDRMask(64, 128)}},
	} {
		if addressAdded(8, update) {
			t.Errorf("%s update counted as an added address", name)
		}
	}
}

func TestStaticReapplicationFollowsTheAddressUpdate(t *testing.T) {
	t.Parallel()
	link := &netlink.Dummy{Index: 8}
	value := config.Config{WAN: config.WAN{StaticAddress: "10.20.30.2/24", StaticRoutes: []string{"198.51.100.0/24"}}}
	addressing, err := value.WAN.Addressing()
	if err != nil {
		t.Fatal(err)
	}
	static := net.IPNet{IP: net.IPv4(10, 20, 30, 2), Mask: net.CIDRMask(24, 32)}
	other := net.IPNet{IP: net.IPv4(192, 0, 2, 50), Mask: net.CIDRMask(24, 32)}
	withoutRoutes := value
	withoutRoutes.WAN.StaticRoutes = nil
	for name, test := range map[string]struct {
		value  config.Config
		update netlink.AddrUpdate
		want   bool
	}{
		"static address deleted":      {value, netlink.AddrUpdate{LinkIndex: 8, LinkAddress: static}, true},
		"address added":               {value, netlink.AddrUpdate{NewAddr: true, LinkIndex: 8, LinkAddress: other}, true},
		"address added, no routes":    {withoutRoutes, netlink.AddrUpdate{NewAddr: true, LinkIndex: 8, LinkAddress: other}, false},
		"other address deleted":       {value, netlink.AddrUpdate{LinkIndex: 8, LinkAddress: other}, false},
		"address added on other link": {value, netlink.AddrUpdate{NewAddr: true, LinkIndex: 9, LinkAddress: other}, false},
	} {
		if got := staticReapplication(test.value, addressing, link, false, test.update) != nil; got != test.want {
			t.Errorf("%s: reapplies %t, want %t", name, got, test.want)
		}
	}
}

func TestFirstFailureForwardsEitherChannel(t *testing.T) {
	t.Parallel()
	for name, fromLeft := range map[string]bool{"left": true, "right": false} {
		left, right := make(chan error, 1), make(chan error, 1)
		if fromLeft {
			left <- errInjectedRouteAdd
		} else {
			right <- errInjectedRouteAdd
		}
		select {
		case err := <-firstFailure(t.Context(), left, right):
			if !errors.Is(err, errInjectedRouteAdd) {
				t.Errorf("%s: forwarded %v", name, err)
			}
		case <-time.After(time.Second):
			t.Errorf("%s: failure was not forwarded", name)
		}
	}
}
