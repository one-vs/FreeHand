//go:build !unix

package home

// syncDir is a no-op where directories cannot be synced.
func syncDir(string) {}
