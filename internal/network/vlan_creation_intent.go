package network

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/vishvananda/netlink"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

type vlanCreationIntent struct {
	Name        string `json:"name"`
	ParentIndex int    `json:"parentIndex"`
	VLANID      int    `json:"vlanID"`
	LinkIndex   int    `json:"linkIndex,omitempty"`
}

type persistedVLANCreationIntent struct {
	intent  vlanCreationIntent
	present bool
}

func loadVLANCreationIntent(vlanCreationIntentPath string) (persistedVLANCreationIntent, error) {
	data, err := os.ReadFile(vlanCreationIntentPath)
	if errors.Is(err, os.ErrNotExist) {
		return persistedVLANCreationIntent{}, nil
	}
	if err != nil {
		return persistedVLANCreationIntent{}, fmt.Errorf("read the VLAN creation intent file: %w", err)
	}
	var intent vlanCreationIntent
	if err := json.Unmarshal(data, &intent); err != nil {
		return persistedVLANCreationIntent{}, fmt.Errorf("parse the VLAN creation intent file %s: %w", vlanCreationIntentPath, err)
	}

	return persistedVLANCreationIntent{intent: intent, present: true}, nil
}

func saveVLANCreationIntent(vlanCreationIntentPath string, intent vlanCreationIntent) error {
	data, err := json.Marshal(intent)
	if err != nil {
		return fmt.Errorf("encode the VLAN creation intent file: %w", err)
	}
	if err := atomicfile.Write(vlanCreationIntentPath, data, filemode.PrivateFile); err != nil {
		return fmt.Errorf("write the VLAN creation intent file: %w", err)
	}

	return nil
}

func removeVLANCreationIntent(vlanCreationIntentPath string) error {
	if err := os.Remove(vlanCreationIntentPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove the VLAN creation intent file: %w", err)
	}

	return nil
}

func (persisted persistedVLANCreationIntent) describesVLAN(vlan *netlink.Vlan) bool {
	if !persisted.present {
		return false
	}
	intent, attributes := persisted.intent, vlan.Attrs()
	if intent.LinkIndex != 0 && intent.LinkIndex != attributes.Index {
		return false
	}

	return intent.Name == attributes.Name && intent.ParentIndex == attributes.ParentIndex && intent.VLANID == vlan.VlanId
}

func deleteCreatedVLANAndItsCreationIntent(vlan netlink.Link, vlanCreationIntentPath string, ops vlanLinkOperations) error {
	if err := ops.deleteLink(vlan); err != nil {
		return fmt.Errorf("delete the VLAN interface %s: %w", vlan.Attrs().Name, err)
	}

	return removeVLANCreationIntent(vlanCreationIntentPath)
}
