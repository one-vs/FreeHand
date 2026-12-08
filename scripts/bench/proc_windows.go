package main

import (
	"os/exec"
	"strconv"
	"syscall"
	"unsafe"
)

var getProcessMemoryInfo = syscall.NewLazyDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

type memoryCounters struct {
	cb                         uint32
	pageFaultCount             uint32
	peakWorkingSetSize         uintptr
	workingSetSize             uintptr
	quotaPeakPagedPoolUsage    uintptr
	quotaPagedPoolUsage        uintptr
	quotaPeakNonPagedPoolUsage uintptr
	quotaNonPagedPoolUsage     uintptr
	pagefileUsage              uintptr
	peakPagefileUsage          uintptr
}

// rss is the working set of process pid in bytes.
func rss(pid int) (uint64, error) {
	h, err := syscall.OpenProcess(0x1000|0x0010, false, uint32(pid)) // QUERY_LIMITED_INFORMATION | VM_READ
	if err != nil {
		return 0, err
	}
	defer syscall.CloseHandle(h)
	var c memoryCounters
	c.cb = uint32(unsafe.Sizeof(c))
	if r, _, err := getProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&c)), uintptr(c.cb)); r == 0 {
		return 0, err
	}
	return uint64(c.workingSetSize), nil
}

// hide gives the child a console of its own that is never shown.
func hide(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}

func killTree(cmd *exec.Cmd) {
	k := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
	hide(k)
	_ = k.Run()
}
