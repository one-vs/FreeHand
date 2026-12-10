//go:build windows

package tool

import (
	"slices"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func alive(pid int) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	ev, _ := windows.WaitForSingleObject(h, 0)
	return ev == uint32(windows.WAIT_TIMEOUT)
}

// descendantAlive reports whether pid is held by a live process created
// before killAt, the earliest moment the kill could have begun. A process
// created at or after killAt only reuses the number of a process that is
// already gone: Windows hands freed process ids out again within seconds when
// many processes start.
func descendantAlive(pid int, killAt time.Time) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return false
	}
	if !time.Unix(0, created.Nanoseconds()).Before(killAt) {
		return false
	}
	ev, _ := windows.WaitForSingleObject(h, 0)
	return ev == uint32(windows.WAIT_TIMEOUT)
}

func killPid(pid int) {
	if h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid)); err == nil {
		_ = windows.TerminateProcess(h, 1)
		windows.CloseHandle(h)
	}
}

// countSleeps scans a process snapshot for live sleep.exe processes created
// before killAt that are one of pids or were started by one of them.
func countSleeps(pids []int, killAt time.Time) int {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	n := 0
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		name := windows.UTF16ToString(e.ExeFile[:])
		if name == "sleep.exe" && (slices.Contains(pids, int(e.ProcessID)) || slices.Contains(pids, int(e.ParentProcessID))) &&
			descendantAlive(int(e.ProcessID), killAt) {
			n++
		}
	}
	return n
}

// currentRSS returns the working set size of this process.
func currentRSS() int64 {
	var c struct {
		cb                                                 uint32
		PageFaultCount                                     uint32
		PeakWorkingSetSize, WorkingSetSize                 uintptr
		QuotaPeakPagedPoolUsage, QuotaPagedPoolUsage       uintptr
		QuotaPeakNonPagedPoolUsage, QuotaNonPagedPoolUsage uintptr
		PagefileUsage, PeakPagefileUsage                   uintptr
	}
	c.cb = uint32(unsafe.Sizeof(c))
	r, _, _ := windows.NewLazySystemDLL("psapi.dll").NewProc("GetProcessMemoryInfo").Call(
		uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&c)), uintptr(c.cb))
	if r == 0 {
		return 0
	}
	return int64(c.WorkingSetSize)
}
