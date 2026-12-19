package service

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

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
		t.Fatalf("reloaded record: %+v", reloaded.ownership)
	}
	if err := reloaded.release(func(ownership *network.StaticOwnership) error {
		ownership.Routes = nil

		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(directory, staticRecordFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an empty record stays on disk: %v", err)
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
		t.Fatalf("a failed change lost its record: %+v", reloaded.ownership)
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
		t.Fatal("a released record ran a change")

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
		t.Fatal("a corrupt record loaded")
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
	for name, test := range map[string]struct {
		value  config.Config
		update netlink.AddrUpdate
		want   bool
	}{
		"static address deleted": {value, netlink.AddrUpdate{LinkIndex: 8, LinkAddress: static}, true},
		"other address deleted":  {value, netlink.AddrUpdate{LinkIndex: 8, LinkAddress: other}, false},
	} {
		if got := staticReapplication(test.value, addressing, link, test.update) != nil; got != test.want {
			t.Errorf("%s: reapplies %t, want %t", name, got, test.want)
		}
	}
}
