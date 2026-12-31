//go:build !windows

package diskspace

import "golang.org/x/sys/unix"

func usage(dir string) (Usage, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return Usage{}, err
	}
	size := uint64(st.Bsize) // #nosec G115 -- a block size is positive.
	return Usage{Free: st.Bavail * size, Total: st.Blocks * size}, nil
}
