package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/filemode"
	"github.com/kjanat/udm-iptv/internal/network"
)

// staticRecordFile lives in runtimeDir. The kernel drops the recorded routes
// and addresses at boot, and the tmpfs drops the record with them.
const staticRecordFile = "static-network.json"

var errStaticRecordReleased = errors.New("the static IPTV network was already released")

// staticRecord serializes the daemon's changes to the static routes and
// address, and keeps on disk what those changes added.
type staticRecord struct {
	mu        sync.Mutex
	path      string
	ownership network.StaticOwnership
	released  bool
}

func loadStaticRecord(directory string) (*staticRecord, error) {
	record := &staticRecord{path: filepath.Join(directory, staticRecordFile)}
	data, err := os.ReadFile(record.path)
	if errors.Is(err, os.ErrNotExist) {
		return record, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the static network record: %w", err)
	}
	if err := json.Unmarshal(data, &record.ownership); err != nil {
		return nil, fmt.Errorf("parse the static network record %s: %w", record.path, err)
	}

	return record, nil
}

// change runs apply on the recorded ownership and saves the result, even
// when apply fails part way.
func (record *staticRecord) change(apply func(*network.StaticOwnership) error) error {
	record.mu.Lock()
	defer record.mu.Unlock()
	if record.released {
		return errStaticRecordReleased
	}

	return errors.Join(apply(&record.ownership), record.save())
}

// release runs remove once and refuses every later change.
func (record *staticRecord) release(remove func(*network.StaticOwnership) error) error {
	record.mu.Lock()
	defer record.mu.Unlock()
	if record.released {
		return nil
	}
	record.released = true

	return errors.Join(remove(&record.ownership), record.save())
}

func (record *staticRecord) save() error {
	if len(record.ownership.Routes) == 0 && len(record.ownership.Addresses) == 0 {
		if err := os.Remove(record.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove the static network record: %w", err)
		}

		return nil
	}
	data, err := json.Marshal(record.ownership)
	if err != nil {
		return fmt.Errorf("encode the static network record: %w", err)
	}
	if err := atomicfile.Write(record.path, data, filemode.PrivateFile); err != nil {
		return fmt.Errorf("write the static network record: %w", err)
	}

	return nil
}
