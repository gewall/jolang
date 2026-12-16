//go:build !windows

package fsstore

import "os"

// syncDir fsyncs a directory so a rename into it survives a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir) // #nosec G304 -- dir is derived from the configured data_dir.
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
