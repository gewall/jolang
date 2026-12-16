//go:build windows

package secret

import (
	"fmt"
	"os"
)

// checkPrivate only checks the file exists on Windows, where access is
// governed by ACLs rather than mode bits. Production runs on Linux.
func checkPrivate(path string) error {
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("master key: %w", err)
	}
	return nil
}
