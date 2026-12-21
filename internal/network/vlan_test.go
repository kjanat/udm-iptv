package network

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/config"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

var (
	errSimulatedKernelLinkLookupFailure   = errors.New("simulated kernel link lookup failure")
	errSimulatedKernelLinkCreationFailure = errors.New("simulated kernel link creation failure")
	errSimulatedKernelLinkDeleteFailure   = errors.New("simulated kernel link delete failure")
	errSimulatedKernelLinkAliasFailure    = errors.New("simulated kernel link alias failure")
	errSimulatedProcessDeath              = errors.New("simulated process death during the VLAN creation")
)

type simulatedKernelVLANLinkTable struct {
	linksByIndex   map[int]netlink.Vlan
	nextLinkIndex  int
	failIndexReads bool
	failDeletes    bool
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
			vlan.Index = stored.Index

			return nil
		},
		deleteLink: func(link netlink.Link) error {
			if table.failDeletes {
				return errSimulatedKernelLinkDeleteFailure
			}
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

const simulatedParentIndex = 2

func simulatedParent() netlink.Link {
	return &netlink.Dummy{Name: "wan-test", Index: simulatedParentIndex}
}

func vlanCreationIntentPathInTemporaryDirectory(t *testing.T) string {
	t.Helper()

	return filepath.Join(t.TempDir(), "vlan-creation-intent.json")
}

func addUnmarkedVLAN(table *simulatedKernelVLANLinkTable, parentIndex, vlanID int) netlink.Vlan {
	attributes := netlink.NewLinkAttrs()
	attributes.Name = "iptv-test"
	attributes.ParentIndex = parentIndex
	vlan := &netlink.Vlan{LinkAttrs: attributes, VlanId: vlanID}
	if err := table.operations().addLink(vlan); err != nil {
		panic(err)
	}

	return table.linksByIndex[vlan.Index]
}

func writeVLANCreationIntent(t *testing.T, vlanCreationIntentPath string, intent vlanCreationIntent) {
	t.Helper()
	data, err := json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicfile.Write(vlanCreationIntentPath, data, filemode.PrivateFile); err != nil {
		t.Fatal(err)
	}
}

func readVLANCreationIntent(t *testing.T, vlanCreationIntentPath string) vlanCreationIntent {
	t.Helper()
	data, err := os.ReadFile(vlanCreationIntentPath)
	if err != nil {
		t.Fatalf("read the VLAN creation intent: %v", err)
	}
	var intent vlanCreationIntent
	if err := json.Unmarshal(data, &intent); err != nil {
		t.Fatal(err)
	}

	return intent
}

func assertVLANCreationIntentAbsent(t *testing.T, vlanCreationIntentPath string) {
	t.Helper()
	if _, err := os.Lstat(vlanCreationIntentPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the VLAN creation intent is still at %s: %v", vlanCreationIntentPath, err)
	}
}

func replaceThePathWithANonEmptyDirectory(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "occupant"), filemode.PrivateDir); err != nil {
		t.Fatal(err)
	}
}

func ensureVLANUntilTheSimulatedProcessDeath(t *testing.T, vlanCreationIntentPath string, ops vlanLinkOperations) {
	t.Helper()
	defer func() {
		recovered := recover()
		if recoveredError, _ := recovered.(error); !errors.Is(recoveredError, errSimulatedProcessDeath) {
			t.Fatalf("the first start ended with %v, want the simulated process death", recovered)
		}
	}()
	_, _ = ensureVLANWithOperations(taggedUplinkConfiguration(), simulatedParent(), vlanCreationIntentPath, ops)
}

func TestEnsureVLANReturnsTheKernelLinkWithTheOwnershipMarker(t *testing.T) {
	t.Parallel()
	table := newSimulatedKernelVLANLinkTable()
	vlanCreationIntentPath := vlanCreationIntentPathInTemporaryDirectory(t)

	created, err := ensureVLANWithOperations(taggedUplinkConfiguration(), simulatedParent(), vlanCreationIntentPath, table.operations())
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
	assertVLANCreationIntentAbsent(t, vlanCreationIntentPath)
}

func TestEnsureVLANReplacesItsUnmarkedVLANAfterAProcessDeathBeforeTheAlias(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		dieDuringTheCreation func(table *simulatedKernelVLANLinkTable) vlanLinkOperations
		wantWrittenIndex     bool
	}{
		"death after the kernel created the VLAN and before its index was written": {
			dieDuringTheCreation: func(table *simulatedKernelVLANLinkTable) vlanLinkOperations {
				ops := table.operations()
				addLink := ops.addLink
				ops.addLink = func(link netlink.Link) error {
					if err := addLink(link); err != nil {
						return err
					}
					panic(errSimulatedProcessDeath)
				}

				return ops
			},
		},
		"death after the index was written and before the alias": {
			dieDuringTheCreation: func(table *simulatedKernelVLANLinkTable) vlanLinkOperations {
				ops := table.operations()
				ops.setLinkAlias = func(netlink.Link, string) error { panic(errSimulatedProcessDeath) }

				return ops
			},
			wantWrittenIndex: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			table := newSimulatedKernelVLANLinkTable()
			vlanCreationIntentPath := vlanCreationIntentPathInTemporaryDirectory(t)
			ensureVLANUntilTheSimulatedProcessDeath(t, vlanCreationIntentPath, test.dieDuringTheCreation(table))
			leftoverIndex, found := table.indexOfName("iptv-test")
			if !found || table.linksByIndex[leftoverIndex].Alias != "" {
				t.Fatalf("the process death left %+v, want one unmarked VLAN", table.linksByIndex)
			}
			intent := readVLANCreationIntent(t, vlanCreationIntentPath)
			if written := intent.LinkIndex == leftoverIndex; written != test.wantWrittenIndex {
				t.Fatalf("the VLAN creation intent %+v holds the index %d of the leftover VLAN: %t, want %t", intent, leftoverIndex, written, test.wantWrittenIndex)
			}

			created, err := ensureVLANWithOperations(taggedUplinkConfiguration(), simulatedParent(), vlanCreationIntentPath, table.operations())
			if err != nil {
				t.Fatalf("the start after the process death failed: %v", err)
			}
			if !owned(created) || created.Attrs().Index == leftoverIndex || len(table.linksByIndex) != 1 {
				t.Fatalf("the start after the process death left %+v and returned %+v", table.linksByIndex, created.Attrs())
			}
			assertVLANCreationIntentAbsent(t, vlanCreationIntentPath)
		})
	}
}

func TestEnsureVLANRefusesAnUnmarkedVLANWithoutACreationIntent(t *testing.T) {
	t.Parallel()
	table := newSimulatedKernelVLANLinkTable()
	foreign := addUnmarkedVLAN(table, simulatedParentIndex, taggedUplinkConfiguration().WAN.VLAN)
	vlanCreationIntentPath := vlanCreationIntentPathInTemporaryDirectory(t)

	created, err := ensureVLANWithOperations(taggedUplinkConfiguration(), simulatedParent(), vlanCreationIntentPath, table.operations())
	if !errors.Is(err, errForeignVLAN) {
		t.Fatalf("ensureVLAN returned %v, %v, want the foreign VLAN refusal", created, err)
	}
	if len(table.linksByIndex) != 1 || table.linksByIndex[foreign.Index].Alias != "" {
		t.Fatalf("the refusal changed the kernel links: %+v", table.linksByIndex)
	}
	assertVLANCreationIntentAbsent(t, vlanCreationIntentPath)
}

func TestEnsureVLANRefusesAnUnmarkedVLANTheCreationIntentDoesNotDescribe(t *testing.T) {
	t.Parallel()
	vlanID := taggedUplinkConfiguration().WAN.VLAN
	tests := map[string]func(foreign netlink.Vlan) vlanCreationIntent{
		"other name": func(foreign netlink.Vlan) vlanCreationIntent {
			return vlanCreationIntent{Name: "iptv-other", ParentIndex: simulatedParentIndex, VLANID: vlanID, LinkIndex: foreign.Index}
		},
		"other parent": func(foreign netlink.Vlan) vlanCreationIntent {
			return vlanCreationIntent{Name: foreign.Name, ParentIndex: simulatedParentIndex + 1, VLANID: vlanID, LinkIndex: foreign.Index}
		},
		"other VLAN ID": func(foreign netlink.Vlan) vlanCreationIntent {
			return vlanCreationIntent{Name: foreign.Name, ParentIndex: simulatedParentIndex, VLANID: vlanID + 1, LinkIndex: foreign.Index}
		},
		"other interface index": func(foreign netlink.Vlan) vlanCreationIntent {
			return vlanCreationIntent{Name: foreign.Name, ParentIndex: simulatedParentIndex, VLANID: vlanID, LinkIndex: foreign.Index + 1}
		},
	}
	for name, mismatchingIntent := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			table := newSimulatedKernelVLANLinkTable()
			foreign := addUnmarkedVLAN(table, simulatedParentIndex, vlanID)
			vlanCreationIntentPath := vlanCreationIntentPathInTemporaryDirectory(t)
			intent := mismatchingIntent(foreign)
			writeVLANCreationIntent(t, vlanCreationIntentPath, intent)

			created, err := ensureVLANWithOperations(taggedUplinkConfiguration(), simulatedParent(), vlanCreationIntentPath, table.operations())
			if !errors.Is(err, errForeignVLAN) {
				t.Fatalf("ensureVLAN returned %v, %v, want the foreign VLAN refusal", created, err)
			}
			if len(table.linksByIndex) != 1 || table.linksByIndex[foreign.Index].Alias != "" {
				t.Fatalf("the refusal changed the kernel links: %+v", table.linksByIndex)
			}
			if kept := readVLANCreationIntent(t, vlanCreationIntentPath); kept != intent {
				t.Fatalf("the refusal changed the VLAN creation intent to %+v, want %+v", kept, intent)
			}
		})
	}
}

func TestEnsureVLANStopsAtAnUnusableCreationIntent(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		spoilTheCreationIntent func(t *testing.T, vlanCreationIntentPath string)
		wantMessage            string
	}{
		"corrupt": {
			spoilTheCreationIntent: func(t *testing.T, vlanCreationIntentPath string) {
				t.Helper()
				if err := atomicfile.Write(vlanCreationIntentPath, []byte("{"), filemode.PrivateFile); err != nil {
					t.Fatal(err)
				}
			},
			wantMessage: "parse the VLAN creation intent file",
		},
		"unreadable": {
			spoilTheCreationIntent: replaceThePathWithANonEmptyDirectory,
			wantMessage:            "read the VLAN creation intent file",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			table := newSimulatedKernelVLANLinkTable()
			leftover := addUnmarkedVLAN(table, simulatedParentIndex, taggedUplinkConfiguration().WAN.VLAN)
			vlanCreationIntentPath := vlanCreationIntentPathInTemporaryDirectory(t)
			test.spoilTheCreationIntent(t, vlanCreationIntentPath)

			created, err := ensureVLANWithOperations(taggedUplinkConfiguration(), simulatedParent(), vlanCreationIntentPath, table.operations())
			if err == nil || !strings.Contains(err.Error(), test.wantMessage) {
				t.Fatalf("ensureVLAN returned %v, %v, want an error naming %q", created, err, test.wantMessage)
			}
			if len(table.linksByIndex) != 1 || table.linksByIndex[leftover.Index].Alias != "" {
				t.Fatalf("the failed start changed the kernel links: %+v", table.linksByIndex)
			}
		})
	}
}

func TestEnsureVLANCreatesNoVLANWhenTheCreationIntentWriteFails(t *testing.T) {
	t.Parallel()
	table := newSimulatedKernelVLANLinkTable()
	directory := t.TempDir()
	danglingDirectorySymlink := filepath.Join(directory, "dangling")
	if err := os.Symlink(filepath.Join(directory, "absent", "directory"), danglingDirectorySymlink); err != nil {
		t.Fatal(err)
	}
	vlanCreationIntentPathBelowADanglingSymlink := filepath.Join(danglingDirectorySymlink, "vlan-creation-intent.json")

	created, err := ensureVLANWithOperations(taggedUplinkConfiguration(), simulatedParent(), vlanCreationIntentPathBelowADanglingSymlink, table.operations())
	if err == nil || !strings.Contains(err.Error(), "write the VLAN creation intent file") {
		t.Fatalf("ensureVLAN returned %v, %v, want the intent write failure", created, err)
	}
	if len(table.linksByIndex) != 0 {
		t.Fatalf("the failed intent write still created %+v", table.linksByIndex)
	}
}

func TestEnsureVLANRemovesTheCreationIntentWhenTheKernelRefusesTheVLAN(t *testing.T) {
	t.Parallel()
	table := newSimulatedKernelVLANLinkTable()
	vlanCreationIntentPath := vlanCreationIntentPathInTemporaryDirectory(t)
	ops := table.operations()
	ops.addLink = func(netlink.Link) error { return errSimulatedKernelLinkCreationFailure }

	created, err := ensureVLANWithOperations(taggedUplinkConfiguration(), simulatedParent(), vlanCreationIntentPath, ops)
	if !errors.Is(err, errSimulatedKernelLinkCreationFailure) {
		t.Fatalf("ensureVLAN returned %v, %v, want the creation failure", created, err)
	}
	assertVLANCreationIntentAbsent(t, vlanCreationIntentPath)
}

func TestEnsureVLANDeletesTheVLANWhenTheIndexWriteFails(t *testing.T) {
	t.Parallel()
	table := newSimulatedKernelVLANLinkTable()
	vlanCreationIntentPath := vlanCreationIntentPathInTemporaryDirectory(t)
	ops := table.operations()
	addLink := ops.addLink
	ops.addLink = func(link netlink.Link) error {
		if err := addLink(link); err != nil {
			return err
		}
		replaceThePathWithANonEmptyDirectory(t, vlanCreationIntentPath)

		return nil
	}

	created, err := ensureVLANWithOperations(taggedUplinkConfiguration(), simulatedParent(), vlanCreationIntentPath, ops)
	if err == nil || !strings.Contains(err.Error(), "write the VLAN creation intent file") {
		t.Fatalf("ensureVLAN returned %v, %v, want the index write failure", created, err)
	}
	if len(table.linksByIndex) != 0 {
		t.Fatalf("the VLAN survived the failed index write: %+v", table.linksByIndex)
	}
}

func TestEnsureVLANDeletesTheVLANWhenTheCreationIntentRemovalFails(t *testing.T) {
	t.Parallel()
	table := newSimulatedKernelVLANLinkTable()
	vlanCreationIntentPath := vlanCreationIntentPathInTemporaryDirectory(t)
	ops := table.operations()
	setLinkUp := ops.setLinkUp
	ops.setLinkUp = func(link netlink.Link) error {
		if err := setLinkUp(link); err != nil {
			return err
		}
		replaceThePathWithANonEmptyDirectory(t, vlanCreationIntentPath)

		return nil
	}

	created, err := ensureVLANWithOperations(taggedUplinkConfiguration(), simulatedParent(), vlanCreationIntentPath, ops)
	if err == nil || !strings.Contains(err.Error(), "remove the VLAN creation intent file") {
		t.Fatalf("ensureVLAN returned %v, %v, want the intent removal failure", created, err)
	}
	if len(table.linksByIndex) != 0 {
		t.Fatalf("the VLAN survived the failed intent removal: %+v", table.linksByIndex)
	}
}

func TestEnsureVLANLeavesTheCreationIntentWhenTheFailedVLANDeleteFails(t *testing.T) {
	t.Parallel()
	table := newSimulatedKernelVLANLinkTable()
	table.failDeletes = true
	vlanCreationIntentPath := vlanCreationIntentPathInTemporaryDirectory(t)
	ops := table.operations()
	ops.setLinkAlias = func(netlink.Link, string) error { return errSimulatedKernelLinkAliasFailure }

	created, err := ensureVLANWithOperations(taggedUplinkConfiguration(), simulatedParent(), vlanCreationIntentPath, ops)
	if !errors.Is(err, errSimulatedKernelLinkAliasFailure) || !errors.Is(err, errSimulatedKernelLinkDeleteFailure) {
		t.Fatalf("ensureVLAN returned %v, %v, want the alias and delete failures", created, err)
	}
	leftoverIndex, found := table.indexOfName("iptv-test")
	if !found {
		t.Fatalf("the undeletable VLAN is gone: %+v", table.linksByIndex)
	}
	if intent := readVLANCreationIntent(t, vlanCreationIntentPath); intent.LinkIndex != leftoverIndex {
		t.Fatalf("the VLAN creation intent %+v names another VLAN than %d", intent, leftoverIndex)
	}

	table.failDeletes = false
	replacement, err := ensureVLANWithOperations(taggedUplinkConfiguration(), simulatedParent(), vlanCreationIntentPath, table.operations())
	if err != nil {
		t.Fatalf("the next start refused the leftover VLAN of the failed start: %v", err)
	}
	if !owned(replacement) || len(table.linksByIndex) != 1 {
		t.Fatalf("the next start left %+v", table.linksByIndex)
	}
}

func TestEnsureVLANDeletesTheVLANWhenTheKernelReadFails(t *testing.T) {
	t.Parallel()
	table := newSimulatedKernelVLANLinkTable()
	table.failIndexReads = true
	vlanCreationIntentPath := vlanCreationIntentPathInTemporaryDirectory(t)

	created, err := ensureVLANWithOperations(taggedUplinkConfiguration(), simulatedParent(), vlanCreationIntentPath, table.operations())
	if !errors.Is(err, errSimulatedKernelLinkLookupFailure) {
		t.Fatalf("ensureVLAN returned %v, %v, want the lookup failure", created, err)
	}
	if len(table.linksByIndex) != 0 {
		t.Fatalf("the VLAN survived the failed read: %+v", table.linksByIndex)
	}
	assertVLANCreationIntentAbsent(t, vlanCreationIntentPath)
}
