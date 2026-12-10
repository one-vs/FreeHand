//go:build windows

package proc

import (
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// diagPid describes the process now holding pid: created before or after
// since, its image, its parent, and whether it is still alive 10 s later.
// It kills it only when it was created before since (a real survivor).
func diagPid(pid int, since time.Time) string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return fmt.Sprintf("pid %d: open: %v", pid, err)
	}
	defer windows.CloseHandle(h)
	var c, e, k, u windows.Filetime
	_ = windows.GetProcessTimes(h, &c, &e, &k, &u)
	created := time.Unix(0, c.Nanoseconds())
	buf := make([]uint16, 1024)
	n := uint32(len(buf))
	_ = windows.QueryFullProcessImageName(h, 0, &buf[0], &n)
	image := windows.UTF16ToString(buf[:n])
	parent := -1
	if snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0); err == nil {
		var pe windows.ProcessEntry32
		pe.Size = uint32(unsafe.Sizeof(pe))
		for err = windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
			if int(pe.ProcessID) == pid {
				parent = int(pe.ParentProcessID)
			}
		}
		windows.CloseHandle(snap)
	}
	var inJobB int32
	_, _, _ = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob").Call(uintptr(h), 0, uintptr(unsafe.Pointer(&inJobB)))
	inJob := inJobB != 0
	reused := created.After(since)
	alive10 := "n/a"
	if !reused {
		ev, _ := windows.WaitForSingleObject(h, 10000)
		alive10 = fmt.Sprint(ev == uint32(windows.WAIT_TIMEOUT))
		_ = windows.TerminateProcess(h, 1)
	}
	return fmt.Sprintf("DIAG pid %d: created %s (%+v after the kill returned) image %s parent %d inSomeJob %v createdAfterKill(reused) %v alive-after-10s %s",
		pid, created.Format("15:04:05.000"), created.Sub(since), image, parent, inJob, reused, alive10)
}
