//go:build windows

package fsstore

// syncDir is a no-op on Windows, where directories cannot be fsynced and
// NTFS journals renames itself. Production runs on Linux.
func syncDir(string) error { return nil }
