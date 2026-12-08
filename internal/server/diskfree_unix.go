//go:build !windows

package server

import sysunix "golang.org/x/sys/unix"

// diskFree is the space left for this account on the disk of path.
func diskFree(path string) uint64 {
	var st sysunix.Statfs_t
	if sysunix.Statfs(path, &st) != nil {
		return 0
	}
	return uint64(st.Bavail) * uint64(st.Bsize)
}
