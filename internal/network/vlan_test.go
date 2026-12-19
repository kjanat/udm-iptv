package network

import (
	"errors"
	"net"
	"testing"

	"github.com/vishvananda/netlink"

	"github.com/kjanat/udm-iptv/internal/config"
)

var errSimulatedKernelLinkLookupFailure = errors.New("simulated kernel link lookup failure")

type simulatedKernelVLANLinkTable struct {
	linksByIndex   map[int]netlink.Vlan
	nextLinkIndex  int
	failIndexReads bool
}

func newSimulatedKernelVLANLinkTable() *simulatedKernelVLANLinkTable {
	return &simulatedKernelVLANLinkTable{linksByIndex: map[int]netlink.Vlan{}, nextLinkIndex: 10}
}

func (table *simulatedKernelVLANLinkTable) indexOfName(name string) (int, bool) {
	for index, link := range table.linksByIndex {
		if link.Name == name {
			return index, true
		}
	}

	return 0, false
}

func (table *simulatedKernelVLANLinkTable) resolveIndexLikeNetlink(attributes *netlink.LinkAttrs) int {
	if attributes.Index == 0 {
		if index, found := table.indexOfName(attributes.Name); found {
			attributes.Index = index
		}
	}

	return attributes.Index
}

func (table *simulatedKernelVLANLinkTable) updateKernelLink(link netlink.Link, update func(*netlink.Vlan)) error {
	index := table.resolveIndexLikeNetlink(link.Attrs())
	stored, found := table.linksByIndex[index]
	if !found {
		return netlink.LinkNotFoundError{}
	}
	update(&stored)
	table.linksByIndex[index] = stored

	return nil
}

func (table *simulatedKernelVLANLinkTable) operations() vlanLinkOperations {
	return vlanLinkOperations{
		findLinkByName: func(name string) (netlink.Link, error) {
			if index, found := table.indexOfName(name); found {
				stored := table.linksByIndex[index]

				return &stored, nil
			}

			return nil, netlink.LinkNotFoundError{}
		},
		findLinkByIndex: func(index int) (netlink.Link, error) {
			if table.failIndexReads {
				return nil, errSimulatedKernelLinkLookupFailure
			}
			stored, found := table.linksByIndex[index]
			if !found {
				return nil, netlink.LinkNotFoundError{}
			}

			return &stored, nil
		},
		addLink: func(link netlink.Link) error {
			vlan, ok := link.(*netlink.Vlan)
			if !ok {
				return errInterfaceNotVLAN
			}
			stored := *vlan
			stored.Index = table.nextLinkIndex
			stored.Alias = ""
			table.linksByIndex[stored.Index] = stored
			table.nextLinkIndex++

			return nil
		},
		deleteLink: func(link netlink.Link) error {
			index := table.resolveIndexLikeNetlink(link.Attrs())
			delete(table.linksByIndex, index)

			return nil
		},
		setLinkAlias: func(link netlink.Link, alias string) error {
			return table.updateKernelLink(link, func(stored *netlink.Vlan) { stored.Alias = alias })
		},
		setLinkHardwareAddr: func(link netlink.Link, address net.HardwareAddr) error {
			return table.updateKernelLink(link, func(stored *netlink.Vlan) { stored.HardwareAddr = address })
		},
		setLinkUp: func(link netlink.Link) error {
			return table.updateKernelLink(link, func(stored *netlink.Vlan) { stored.Flags |= net.FlagUp })
		},
	}
}

func taggedUplinkConfiguration() config.Config {
	value := config.DefaultKPN()
	value.WAN.Interface = "wan-test"
	value.WAN.VLANInterface = "iptv-test"
	value.WAN.VLANMAC = "02:00:00:00:00:04"

	return value
}

func TestEnsureVLANReturnsTheKernelLinkWithTheOwnershipMarker(t *testing.T) {
	t.Parallel()
	table := newSimulatedKernelVLANLinkTable()
	parent := &netlink.Dummy{Name: "wan-test", Index: 2}

	created, err := ensureVLANWithOperations(taggedUplinkConfiguration(), parent, table.operations())
	if err != nil {
		t.Fatal(err)
	}
	if !owned(created) {
		t.Fatalf("the created VLAN carries alias %q, want %q", created.Attrs().Alias, linkAlias)
	}
	stored, found := table.linksByIndex[created.Attrs().Index]
	if !found {
		t.Fatalf("the kernel lists no link at the created VLAN index %d", created.Attrs().Index)
	}
	if created.Attrs().HardwareAddr.String() != stored.HardwareAddr.String() || created.Attrs().Flags != stored.Flags {
		t.Fatalf("the created VLAN %+v differs from the kernel link %+v", created.Attrs(), stored.LinkAttrs)
	}
}

func TestEnsureVLANDeletesTheVLANWhenTheKernelReadFails(t *testing.T) {
	t.Parallel()
	table := newSimulatedKernelVLANLinkTable()
	table.failIndexReads = true
	parent := &netlink.Dummy{Name: "wan-test", Index: 2}

	created, err := ensureVLANWithOperations(taggedUplinkConfiguration(), parent, table.operations())
	if !errors.Is(err, errSimulatedKernelLinkLookupFailure) {
		t.Fatalf("ensureVLAN returned %v, %v, want the lookup failure", created, err)
	}
	if len(table.linksByIndex) != 0 {
		t.Fatalf("the VLAN survived the failed read: %+v", table.linksByIndex)
	}
}
