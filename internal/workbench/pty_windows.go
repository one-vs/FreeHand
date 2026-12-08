//go:build windows

package workbench

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// conPTY is a shell attached to a Windows pseudo-console.
type conPTY struct {
	hpc     windows.Handle
	in      *os.File // our end of the console's input
	out     *os.File // our end of the console's output
	process windows.Handle
	pid     uint32

	closeOnce sync.Once
	done      chan struct{}
}

var (
	kernel32                      = windows.NewLazySystemDLL("kernel32.dll")
	procUpdateProcThreadAttribute = kernel32.NewProc("UpdateProcThreadAttribute")
)

func defaultShell() []string {
	for _, name := range []string{"pwsh.exe", "powershell.exe"} {
		if p, err := exec.LookPath(name); err == nil {
			return []string{p, "-NoLogo"}
		}
	}
	if c := os.Getenv("ComSpec"); c != "" {
		return []string{c}
	}
	return []string{`C:\Windows\System32\cmd.exe`}
}

func startPTY(shell []string, cwd string, rows, cols int) (pty, error) {
	if err := kernel32.NewProc("CreatePseudoConsole").Find(); err != nil {
		return nil, errors.New("this version of Windows has no pseudo-console (ConPTY)")
	}
	if len(shell) == 0 {
		shell = defaultShell()
	}
	var inR, inW, outR, outW windows.Handle
	if err := windows.CreatePipe(&inR, &inW, nil, 0); err != nil {
		return nil, err
	}
	if err := windows.CreatePipe(&outR, &outW, nil, 0); err != nil {
		closeHandles(inR, inW)
		return nil, err
	}
	var hpc windows.Handle
	size := windows.Coord{X: int16(cols), Y: int16(rows)}
	if err := windows.CreatePseudoConsole(size, inR, outW, 0, &hpc); err != nil {
		closeHandles(inR, inW, outR, outW)
		return nil, err
	}
	// The console holds its own references to these ends now.
	closeHandles(inR, outW)

	p := &conPTY{hpc: hpc, in: os.NewFile(uintptr(inW), "conpty-in"), out: os.NewFile(uintptr(outR), "conpty-out"),
		done: make(chan struct{})}
	if err := p.spawn(shell, cwd); err != nil {
		windows.ClosePseudoConsole(hpc)
		_ = p.in.Close()
		_ = p.out.Close()
		return nil, err
	}
	return p, nil
}

func closeHandles(hs ...windows.Handle) {
	for _, h := range hs {
		_ = windows.CloseHandle(h)
	}
}

func (p *conPTY) spawn(shell []string, cwd string) error {
	attrs, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return err
	}
	defer attrs.Delete()
	// The attribute's value is the console handle itself, not a pointer to it.
	r1, _, e := procUpdateProcThreadAttribute.Call(uintptr(unsafe.Pointer(attrs.List())), 0,
		windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, uintptr(p.hpc), unsafe.Sizeof(p.hpc), 0, 0)
	if r1 == 0 {
		return e
	}
	si := &windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	si.Cb = uint32(unsafe.Sizeof(*si))
	// Without this flag a child of a process whose standard handles are
	// redirected writes to those handles instead of the console.
	si.Flags = windows.STARTF_USESTDHANDLES

	args := make([]string, len(shell))
	for i, a := range shell {
		args[i] = syscall.EscapeArg(a)
	}
	cmdline, err := windows.UTF16PtrFromString(strings.Join(args, " "))
	if err != nil {
		return err
	}
	dir, err := windows.UTF16PtrFromString(cwd)
	if err != nil {
		return err
	}
	env := append(os.Environ(), "TERM=xterm-256color", "COLORTERM=truecolor")
	block, err := envBlock(env)
	if err != nil {
		return err
	}
	var pi windows.ProcessInformation
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT)
	if err := withCtrlC(func() error {
		return windows.CreateProcess(nil, cmdline, nil, nil, false, flags, block, dir, &si.StartupInfo, &pi)
	}); err != nil {
		return err
	}
	_ = windows.CloseHandle(pi.Thread)
	p.process, p.pid = pi.Process, pi.ProcessId
	return nil
}

func envBlock(env []string) (*uint16, error) {
	var b []uint16
	for _, kv := range env {
		u, err := windows.UTF16FromString(kv)
		if err != nil {
			return nil, err
		}
		b = append(b, u...)
	}
	b = append(b, 0)
	return &b[0], nil
}

func (p *conPTY) Read(b []byte) (int, error) { return p.out.Read(b) }

func (p *conPTY) Write(b []byte) (int, error) { return p.in.Write(b) }

func (p *conPTY) Resize(rows, cols int) error {
	return windows.ResizePseudoConsole(p.hpc, windows.Coord{X: int16(cols), Y: int16(rows)})
}

func (p *conPTY) Wait() int {
	_, _ = windows.WaitForSingleObject(p.process, windows.INFINITE)
	var code uint32
	_ = windows.GetExitCodeProcess(p.process, &code)
	close(p.done)
	return int(int32(code))
}

// Hangup closes the console, which signals CTRL_CLOSE to every process
// attached to it, and then ends the shell if it is still there.
func (p *conPTY) Hangup() {
	p.closeConsole()
	select {
	case <-p.done:
		return
	case <-time.After(2 * time.Second):
	}
	_ = windows.TerminateProcess(p.process, 1)
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
	}
}

// closeConsole closes the pseudo-console; its output pipe then reaches EOF.
// The reader keeps draining the pipe meanwhile, so the call does not block.
func (p *conPTY) closeConsole() {
	p.closeOnce.Do(func() {
		windows.ClosePseudoConsole(p.hpc)
		_ = p.in.Close()
	})
}

func (p *conPTY) Release() {
	p.closeConsole()
	_ = windows.CloseHandle(p.process)
	go func() {
		// The output pipe ends when the console is gone; close our end after
		// the reader had its chance to drain it.
		time.Sleep(2 * time.Second)
		_ = p.out.Close()
	}()
}

var (
	ctrlCMu                   sync.Mutex
	procSetConsoleCtrlHandler = kernel32.NewProc("SetConsoleCtrlHandler")
)

// ignoreCtrlC is the "ignore Ctrl+C" bit of a process's console flags; a new
// process inherits it.
const ignoreCtrlC = 1

// withCtrlC runs create with this process's "ignore Ctrl+C" flag cleared, so
// a shell started by it can be interrupted with Ctrl+C, and then sets the
// flag back as it was.
func withCtrlC(create func() error) error {
	ctrlCMu.Lock()
	defer ctrlCMu.Unlock()
	params := windows.RtlGetCurrentPeb().ProcessParameters
	if params == nil || params.ConsoleFlags&ignoreCtrlC == 0 {
		return create()
	}
	_, _, _ = procSetConsoleCtrlHandler.Call(0, 0)
	defer func() { _, _, _ = procSetConsoleCtrlHandler.Call(0, 1) }()
	return create()
}
