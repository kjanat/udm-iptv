package atomicfile

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/kjanat/udm-iptv/internal/filemode"
)

type temporaryFile interface {
	io.Writer
	Name() string
	Chmod(mode os.FileMode) error
	Sync() error
	Close() error
}

type directoryHandle interface {
	Chmod(mode os.FileMode) error
	Sync() error
	Close() error
}

var (
	createTemporaryFile = createTemporaryFileOnDisk
	openDirectory       = openDirectoryOnDisk
)

// Copy atomically replaces target with source's content, mode preserved as executable.
func Copy(source, target string) error {
	input, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("open %s: %w", source, err)
	}
	defer closeIgnoringError(input)

	return replace(target, filemode.Executable, func(output io.Writer) error {
		if _, err := io.Copy(output, input); err != nil {
			return fmt.Errorf("copy %s to %s: %w", source, target, err)
		}

		return nil
	})
}

// Write atomically replaces path with data, creating parent directories as needed.
func Write(path string, data []byte, mode os.FileMode) error {
	return replace(path, mode, func(output io.Writer) error {
		if _, err := output.Write(data); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}

		return nil
	})
}

// WriteFromReader atomically replaces path with the content of source.
func WriteFromReader(path string, source io.Reader, mode os.FileMode) error {
	return replace(path, mode, func(output io.Writer) error {
		if _, err := io.Copy(output, source); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}

		return nil
	})
}

func replace(path string, mode os.FileMode, fill func(io.Writer) error) error {
	directory := filepath.Dir(path)
	if err := createParentDirectories(directory); err != nil {
		return fmt.Errorf("create parent directory for %s: %w", path, err)
	}
	temporary, err := createTemporaryFile(directory)
	if err != nil {
		return fmt.Errorf("create temporary file for %s: %w", path, err)
	}
	name := temporary.Name()
	defer removeIgnoringError(name)
	if err := temporary.Chmod(mode); err != nil {
		closeIgnoringError(temporary)

		return fmt.Errorf("set file permissions for %s: %w", path, err)
	}
	if err := fill(temporary); err != nil {
		closeIgnoringError(temporary)

		return err
	}
	if err := temporary.Sync(); err != nil {
		closeIgnoringError(temporary)

		return fmt.Errorf("sync %s: %w", path, err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close temporary file for %s: %w", path, err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	if err := SyncDirectory(directory); err != nil {
		return fmt.Errorf("persist replacement of %s: %w", path, err)
	}

	return nil
}

func createParentDirectories(directory string) error {
	missing := missingDirectories(directory)
	if err := os.MkdirAll(directory, filemode.SharedDir); err != nil {
		return fmt.Errorf("make directories: %w", err)
	}
	for _, created := range missing {
		if err := withDirectory(created, setSharedDirectoryMode); err != nil {
			return err
		}
		if err := SyncDirectory(filepath.Dir(created)); err != nil {
			return err
		}
	}

	return nil
}

func missingDirectories(directory string) []string {
	var missing []string
	for current, previous := directory, ""; current != previous; current, previous = filepath.Dir(current), current {
		if _, err := os.Lstat(current); !errors.Is(err, fs.ErrNotExist) {
			break
		}
		missing = append([]string{current}, missing...)
	}

	return missing
}

func setSharedDirectoryMode(directory directoryHandle) error {
	if err := directory.Chmod(filemode.SharedDir); err != nil {
		return fmt.Errorf("set permissions: %w", err)
	}

	return nil
}

// SyncDirectory fsyncs the directory at path.
func SyncDirectory(path string) error {
	return withDirectory(path, func(directory directoryHandle) error {
		if err := directory.Sync(); err != nil {
			return fmt.Errorf("sync: %w", err)
		}

		return nil
	})
}

func withDirectory(path string, action func(directoryHandle) error) error {
	directory, err := openDirectory(path)
	if err != nil {
		return err
	}
	if err := action(directory); err != nil {
		closeIgnoringError(directory)

		return fmt.Errorf("directory %s: %w", path, err)
	}
	if err := directory.Close(); err != nil {
		return fmt.Errorf("close directory %s: %w", path, err)
	}

	return nil
}

func createTemporaryFileOnDisk(directory string) (temporaryFile, error) {
	file, err := os.CreateTemp(directory, ".udm-iptv-*")
	if err != nil {
		return nil, fmt.Errorf("create temporary file in %s: %w", directory, err)
	}

	return file, nil
}

func openDirectoryOnDisk(path string) (directoryHandle, error) {
	directory, err := os.OpenFile(path, os.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, fmt.Errorf("open directory %s: %w", path, err)
	}

	return directory, nil
}

func closeIgnoringError(closer io.Closer) {
	_ = closer.Close()
}

func removeIgnoringError(path string) {
	_ = os.Remove(path)
}
