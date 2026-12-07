//go:build unix

package home

import "os"

// syncDir flushes the directory entry after a rename; errors are ignored because
// some file systems do not support syncing directories.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}
