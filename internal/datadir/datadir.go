// Package datadir prepares jolang's data directory and refuses one that
// other users can read.
package datadir

import (
	"fmt"
	"os"
)

// Prepare creates dir (mode 0700) if needed and checks that it is private to
// its owner. MkdirAll fails by itself when dir exists but is not a directory.
func Prepare(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create data_dir: %w", err)
	}
	return checkPrivate(dir)
}
