//go:build windows

package proc

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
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

// basicAccounting is JOBOBJECT_BASIC_ACCOUNTING_INFORMATION.
type basicAccounting struct {
	TotalUserTime, TotalKernelTime, ThisPeriodTotalUserTime, ThisPeriodTotalKernelTime int64
	TotalPageFaultCount, TotalProcesses, ActiveProcesses, TotalTerminatedProcesses     uint32
}

func activeInJob(t *testing.T, job windows.Handle) uint32 {
	t.Helper()
	var info basicAccounting
	if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
		t.Fatal(err)
	}
	return info.ActiveProcesses
}

// TestJobHoldsWholeTree checks via the job's own accounting that every
// descendant was in the job and is gone after the kill.
func TestJobHoldsWholeTree(t *testing.T) {
	sh := testShell(t)
	out := filepath.Join(t.TempDir(), "out")
	argv := sh.Argv("-c", "sleep 1000 & "+bgPid(sh)+" > '"+sh.HostPath(out)+"'; sleep 1000")
	p, err := Start(exec.Command(argv[0], argv[1:]...))
	if err != nil {
		t.Fatal(err)
	}
	if p.group.job == 0 {
		t.Fatal("process was not assigned to a job")
	}
	readPids(t, out, 1)
	if n := activeInJob(t, p.group.job); n < 3 {
		t.Errorf("job has %d active processes, want shell plus two sleeps", n)
	}
	if err := p.KillTree(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for activeInJob(t, p.group.job) != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := activeInJob(t, p.group.job); n != 0 {
		t.Errorf("%d processes still alive in job after kill", n)
	}
	_, _, _ = p.Wait(context.Background())
}

// TestDescendantAliveByCreationTime: a live process is a survivor of a kill
// only if it was created before the kill; one created later holds a reused
// process id.
func TestDescendantAliveByCreationTime(t *testing.T) {
	sh := testShell(t)
	before := time.Now()
	argv := sh.Argv("-c", "sleep 30")
	p, err := Start(exec.Command(argv[0], argv[1:]...))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, _ = p.Wait(ctx)
	}()
	if !descendantAlive(p.Pid(), time.Now().Add(time.Second)) {
		t.Error("a live process created before the kill is not reported")
	}
	if descendantAlive(p.Pid(), before) {
		t.Error("a process created after the kill is reported as a survivor")
	}
}
