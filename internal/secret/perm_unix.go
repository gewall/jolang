//go:build !windows

package secret

import (
	"fmt"
	"os"
)

// checkPrivate refuses files that the group or other users can access.
func checkPrivate(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("master key: %w", err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		return fmt.Errorf("master key file %s is accessible by other users (mode %04o): run chmod 600", path, mode)
	}
	return nil
}
