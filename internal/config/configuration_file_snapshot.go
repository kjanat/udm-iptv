package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
)

// ErrConfigurationFileChangedByAnotherCommandSinceThisCommandLoadedIt reports
// a refused save. Another command wrote the configuration file after this
// command read it.
var ErrConfigurationFileChangedByAnotherCommandSinceThisCommandLoadedIt = errors.New("another udm-iptv command saved the configuration after this command loaded it, and this command wrote none of its changes. Run this command again")

// ConfigurationFileSnapshot holds the bytes of a configuration file, or its
// absence, at the moment a command read it.
type ConfigurationFileSnapshot struct {
	fileExisted  bool
	fileContents []byte
}

// ReadConfigurationFileSnapshot reads the file at path. A missing file gives
// the snapshot of an absent file.
func ReadConfigurationFileSnapshot(path string) (ConfigurationFileSnapshot, error) {
	contents, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ConfigurationFileSnapshot{}, nil
	}
	if err != nil {
		return ConfigurationFileSnapshot{}, fmt.Errorf("read configuration: %w", err)
	}

	return ConfigurationFileSnapshot{fileExisted: true, fileContents: contents}, nil
}

// IsIdenticalTo reports whether both snapshots saw the same file contents, or
// both saw no file.
func (snapshot ConfigurationFileSnapshot) IsIdenticalTo(other ConfigurationFileSnapshot) bool {
	return snapshot.fileExisted == other.fileExisted && bytes.Equal(snapshot.fileContents, other.fileContents)
}

// FileContents returns the bytes of the file, nil when there was none.
func (snapshot ConfigurationFileSnapshot) FileContents() []byte {
	return snapshot.fileContents
}

// RefuseToReplaceAConfigurationFileChangedSince reads the file at path again
// and returns ErrConfigurationFileChangedByAnotherCommandSinceThisCommandLoadedIt
// when it differs from loaded. Call it under the installer lock.
func RefuseToReplaceAConfigurationFileChangedSince(path string, loaded ConfigurationFileSnapshot) (ConfigurationFileSnapshot, error) {
	configurationFileBeingReplaced, err := ReadConfigurationFileSnapshot(path)
	if err != nil {
		return ConfigurationFileSnapshot{}, fmt.Errorf("check the configuration being replaced: %w", err)
	}
	if !configurationFileBeingReplaced.IsIdenticalTo(loaded) {
		return ConfigurationFileSnapshot{}, ErrConfigurationFileChangedByAnotherCommandSinceThisCommandLoadedIt
	}

	return configurationFileBeingReplaced, nil
}
