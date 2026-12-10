//go:build !windows

package tool

import "time"

// diagPid describes nothing elsewhere than on Windows.
func diagPid(int, time.Time) string { return "" }
