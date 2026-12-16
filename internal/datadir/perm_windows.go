//go:build windows

package datadir

// checkPrivate accepts any directory on Windows, where access is governed by
// ACLs rather than mode bits. Production runs on Linux.
func checkPrivate(string) error { return nil }
