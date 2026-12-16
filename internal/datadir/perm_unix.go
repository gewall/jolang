//go:build !windows

package datadir

import (
	"fmt"
	"os"
)

func checkPrivate(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("data_dir: %w", err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		return fmt.Errorf("data_dir %s is accessible by other users (mode %04o): run chmod 700", dir, mode)
	}
	return nil
}
