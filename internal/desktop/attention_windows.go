package desktop

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32         = windows.NewLazySystemDLL("user32.dll")
	flashWindowEx  = user32.NewProc("FlashWindowEx")
	isWindowVisble = user32.NewProc("IsWindowVisible")
)

type flashInfo struct {
	size    uint32
	hwnd    windows.HWND
	flags   uint32
	count   uint32
	timeout uint32
}

const (
	flashAll      = 0x3 // caption and taskbar button
	flashUntilFG  = 0xC // until the window comes to the front
	flashInfoSize = uint32(unsafe.Sizeof(flashInfo{}))
)

// attention flashes the app's window on the taskbar until it is in front.
func attention() {
	pid := uint32(windows.GetCurrentProcessId())
	cb := syscall.NewCallback(func(hwnd windows.HWND, _ uintptr) uintptr {
		var owner uint32
		if _, err := windows.GetWindowThreadProcessId(hwnd, &owner); err != nil || owner != pid {
			return 1
		}
		if visible, _, _ := isWindowVisble.Call(uintptr(hwnd)); visible == 0 {
			return 1
		}
		fi := flashInfo{size: flashInfoSize, hwnd: hwnd, flags: flashAll | flashUntilFG}
		_, _, _ = flashWindowEx.Call(uintptr(unsafe.Pointer(&fi)))
		return 0
	})
	_ = windows.EnumWindows(cb, nil)
}
