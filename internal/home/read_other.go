//go:build !windows

package home

import "os"

// readShared reads path; elsewhere than on Windows an open never stands in the
// way of a rename.
func readShared(path string) ([]byte, error) { return os.ReadFile(path) }

// busy is false: elsewhere than on Windows replacing a file does not refuse
// opening it.
func busy(error) bool { return false }

// replaceBusy is false: a rename is not refused because the file is open.
func replaceBusy(error) bool { return false }

// replace renames from over to.
func replace(from, to string) error { return os.Rename(from, to) }
