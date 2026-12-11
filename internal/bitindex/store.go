package bitindex

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// SidecarSuffix is appended to an archive path to locate its bit index.
const SidecarSuffix = ".bitindex"

// SidecarPath returns the sidecar path for an archive.
func SidecarPath(archivePath string) string {
	return archivePath + SidecarSuffix
}

// Save writes the index atomically next to the archive.
func Save(path string, ix *Index, identity Identity) error {
	data, err := ix.Encode(identity)
	if err != nil {
		return err
	}
	target := SidecarPath(path)
	tmp, err := os.CreateTemp(filepath.Dir(target), ".bitindex-*")
	if err != nil {
		return err
	}
	stage := tmp.Name()
	cleanup := func() { _ = os.Remove(stage) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(stage, target); err != nil {
		cleanup()
		return err
	}
	return nil
}

// Load reads and validates the sidecar for the given archive identity. A
// missing sidecar is reported with ErrMissing so callers can build or fall
// back rather than treating it as corruption.
func Load(path string, identity Identity) (*Index, error) {
	data, err := os.ReadFile(SidecarPath(path))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrMissing
		}
		return nil, err
	}
	return Decode(data, identity)
}

// ErrMissing signals that no sidecar exists for an archive.
var ErrMissing = errors.New("bitindex: no sidecar index")
