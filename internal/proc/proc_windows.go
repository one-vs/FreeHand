//go:build windows

package proc

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procNtResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

// group is a Job Object holding the command and all its descendants. The
// command is created suspended and assigned to the job before it runs, so no
// descendant can escape. If the job cannot be used, the tree is killed with
// taskkill /T instead.
type group struct {
	job windows.Handle
}

func (g *group) start(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_SUSPENDED | windows.CREATE_NEW_PROCESS_GROUP,
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_SUSPEND_RESUME,
		false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fmt.Errorf("open process: %w", err)
	}
	defer windows.CloseHandle(h)
	if job, err := newKillJob(); err == nil {
		if windows.AssignProcessToJobObject(job, h) == nil {
			g.job = job
		} else {
			windows.CloseHandle(job)
		}
	}
	if r, _, _ := procNtResumeProcess.Call(uintptr(h)); r != 0 {
		_ = g.kill(cmd)
		_ = cmd.Wait()
		g.release(true)
		return fmt.Errorf("resume process: NTSTATUS 0x%x", r)
	}
	return nil
}

func newKillJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	if err := setKillOnClose(job, true); err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

func setKillOnClose(job windows.Handle, on bool) error {
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if on {
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	}
	_, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	return err
}

func (g *group) kill(cmd *exec.Cmd) error {
	if g.job != 0 {
		return windows.TerminateJobObject(g.job, 1)
	}
	tk := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
	tk.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := tk.Run(); err != nil {
		return cmd.Process.Kill()
	}
	return nil
}

// release closes the job. After a normal exit the kill-on-close limit is
// lifted first so background processes keep running.
func (g *group) release(killed bool) {
	if g.job == 0 {
		return
	}
	if killed {
		_ = windows.TerminateJobObject(g.job, 1)
	} else {
		_ = setKillOnClose(g.job, false)
	}
	windows.CloseHandle(g.job)
	g.job = 0
}

func exitStatus(st *os.ProcessState) int { return st.ExitCode() }
