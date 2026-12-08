package session

import "golang.org/x/sys/windows"

// windowsRelease is the Windows release as its marketing number ("10", "11").
func windowsRelease() string {
	v := windows.RtlGetVersion()
	if v.MajorVersion == 10 && v.BuildNumber >= 22000 {
		return "11"
	}
	if v.MajorVersion == 10 {
		return "10"
	}
	return "NT"
}
