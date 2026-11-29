//go:build windows

// Package pty opens pseudo-terminals and controls local terminals without
// third-party dependencies. On Windows it uses ConPTY (Windows 10 1809+).
package pty

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

var (
	kernel32                              = syscall.NewLazyDLL("kernel32.dll")
	procCreatePseudoConsole               = kernel32.NewProc("CreatePseudoConsole")
	procResizePseudoConsole               = kernel32.NewProc("ResizePseudoConsole")
	procClosePseudoConsole                = kernel32.NewProc("ClosePseudoConsole")
	procInitializeProcThreadAttributeList = kernel32.NewProc("InitializeProcThreadAttributeList")
	procUpdateProcThreadAttribute         = kernel32.NewProc("UpdateProcThreadAttribute")
	procDeleteProcThreadAttributeList     = kernel32.NewProc("DeleteProcThreadAttributeList")
	procCreateJobObjectW                  = kernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject           = kernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject          = kernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject                = kernel32.NewProc("TerminateJobObject")
	procResumeThread                      = kernel32.NewProc("ResumeThread")
	procSetConsoleMode                    = kernel32.NewProc("SetConsoleMode")
	procGetConsoleScreenBufferInfo        = kernel32.NewProc("GetConsoleScreenBufferInfo")
	procSetConsoleCtrlHandler             = kernel32.NewProc("SetConsoleCtrlHandler")

	ctrlCOnce sync.Once
)

const (
	procThreadAttributePseudoConsole = 0x00020016
	extendedStartupInfoPresent       = 0x00080000
	createUnicodeEnvironment         = 0x00000400
	createSuspended                  = 0x00000004
	startfUseStdHandles              = 0x00000100

	jobObjectExtendedLimitInformation = 9
	jobObjectLimitKillOnJobClose      = 0x00002000

	enableProcessedInput            = 0x0001
	enableLineInput                 = 0x0002
	enableEchoInput                 = 0x0004
	enableVirtualTerminalInput      = 0x0200
	enableVirtualTerminalProcessing = 0x0004
)

// Supported reports whether this Windows has ConPTY.
func Supported() bool { return procCreatePseudoConsole.Find() == nil }

func coord(cols, rows uint16) uintptr { return uintptr(uint32(cols) | uint32(rows)<<16) }

type startupInfoEx struct {
	syscall.StartupInfo
	attrList *byte
}

type jobBasicLimit struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type jobExtendedLimit struct {
	Basic                 jobBasicLimit
	IoInfo                [6]uint64
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

// Console is a child process attached to a ConPTY. Read gives its output,
// Write sends keyboard input.
type Console struct {
	in, out  *os.File // our ends: input write side, output read side
	hpc      uintptr
	process  syscall.Handle
	job      syscall.Handle
	pid      int
	mu       sync.Mutex // guards hpc against use after ClosePseudoConsole
	closed   bool
	doneOnce sync.Once
}

// StartConsole starts argv on a new ConPTY of the given size. argv[0] is
// resolved with exec.LookPath, so "cmd", "pwsh" and "claude" work.
func StartConsole(argv []string, dir string, env []string, cols, rows uint16) (*Console, error) {
	if len(argv) == 0 {
		return nil, errors.New("empty command")
	}
	if !Supported() {
		return nil, errors.New("ConPTY is not available (Windows 10 1809 or later is needed)")
	}
	if cols == 0 || rows == 0 {
		cols, rows = 120, 40
	}
	// A process started with CREATE_NEW_PROCESS_GROUP (the daemon) or by
	// sshd has Ctrl-C disabled, and children inherit that flag. Clear it, so
	// that Ctrl-C (0x03) typed into a session stops the program there.
	ctrlCOnce.Do(func() { procSetConsoleCtrlHandler.Call(0, 0) })
	exe, err := exec.LookPath(argv[0])
	if err != nil {
		return nil, err
	}
	// ptyIn: console reads keyboard input from it; ptyOut: console writes output to it.
	var ptyInR, ptyInW, ptyOutR, ptyOutW syscall.Handle
	if err := syscall.CreatePipe(&ptyInR, &ptyInW, nil, 0); err != nil {
		return nil, err
	}
	if err := syscall.CreatePipe(&ptyOutR, &ptyOutW, nil, 0); err != nil {
		syscall.CloseHandle(ptyInR)
		syscall.CloseHandle(ptyInW)
		return nil, err
	}
	c := &Console{in: os.NewFile(uintptr(ptyInW), "conpty-in"), out: os.NewFile(uintptr(ptyOutR), "conpty-out")}
	closeSide := func() { syscall.CloseHandle(ptyInR); syscall.CloseHandle(ptyOutW) }
	fail := func(e error) (*Console, error) {
		closeSide()
		c.closeConsole()
		c.in.Close()
		c.out.Close()
		if c.job != 0 {
			syscall.CloseHandle(c.job)
		}
		return nil, e
	}
	if hr, _, _ := procCreatePseudoConsole.Call(coord(cols, rows), uintptr(ptyInR), uintptr(ptyOutW), 0, uintptr(unsafe.Pointer(&c.hpc))); hr != 0 {
		return fail(syscall.Errno(hr))
	}

	var size uintptr
	procInitializeProcThreadAttributeList.Call(0, 1, 0, uintptr(unsafe.Pointer(&size)))
	if size == 0 {
		return fail(errors.New("InitializeProcThreadAttributeList: no size"))
	}
	attr := make([]byte, size)
	if ok, _, e := procInitializeProcThreadAttributeList.Call(uintptr(unsafe.Pointer(&attr[0])), 1, 0, uintptr(unsafe.Pointer(&size))); ok == 0 {
		return fail(e)
	}
	defer procDeleteProcThreadAttributeList.Call(uintptr(unsafe.Pointer(&attr[0])))
	if ok, _, e := procUpdateProcThreadAttribute.Call(uintptr(unsafe.Pointer(&attr[0])), 0, procThreadAttributePseudoConsole,
		c.hpc, unsafe.Sizeof(c.hpc), 0, 0); ok == 0 {
		return fail(e)
	}

	si := startupInfoEx{attrList: &attr[0]}
	si.Cb = uint32(unsafe.Sizeof(si))
	// With redirected parent stdio (the daemon logs to a file), the child
	// would otherwise inherit those handles instead of the ConPTY.
	si.Flags = startfUseStdHandles

	cmdline := syscall.EscapeArg(exe)
	for _, a := range argv[1:] {
		cmdline += " " + syscall.EscapeArg(a)
	}
	exeP, err := syscall.UTF16PtrFromString(exe)
	if err != nil {
		return fail(err)
	}
	cmdP, err := syscall.UTF16PtrFromString(cmdline)
	if err != nil {
		return fail(err)
	}
	var dirP *uint16
	if dir != "" {
		if dirP, err = syscall.UTF16PtrFromString(dir); err != nil {
			return fail(err)
		}
	}
	envBlock := makeEnvBlock(env)
	var envP *uint16
	if envBlock != nil {
		envP = &envBlock[0]
	}

	// The job object lets Kill end the whole process tree, and ends the tree
	// if the daemon dies (like SIGHUP when a unix PTY master closes).
	if h, _, _ := procCreateJobObjectW.Call(0, 0); h != 0 {
		c.job = syscall.Handle(h)
		var info jobExtendedLimit
		info.Basic.LimitFlags = jobObjectLimitKillOnJobClose
		procSetInformationJobObject.Call(h, jobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
	}

	var pi syscall.ProcessInformation
	flags := uint32(extendedStartupInfoPresent | createUnicodeEnvironment | createSuspended)
	if err := syscall.CreateProcess(exeP, cmdP, nil, nil, false, flags, envP, dirP, &si.StartupInfo, &pi); err != nil {
		return fail(err)
	}
	if c.job != 0 {
		if ok, _, _ := procAssignProcessToJobObject.Call(uintptr(c.job), uintptr(pi.Process)); ok == 0 {
			syscall.CloseHandle(c.job)
			c.job = 0
		}
	}
	procResumeThread.Call(uintptr(pi.Thread))
	syscall.CloseHandle(pi.Thread)
	closeSide()
	c.process = pi.Process
	c.pid = int(pi.ProcessId)
	return c, nil
}

func makeEnvBlock(env []string) []uint16 {
	if env == nil {
		return nil
	}
	var b []uint16
	for _, kv := range env {
		if kv == "" {
			continue
		}
		b = append(b, utf16.Encode([]rune(kv))...)
		b = append(b, 0)
	}
	if len(b) == 0 {
		b = append(b, 0)
	}
	return append(b, 0)
}

func (c *Console) Read(p []byte) (int, error) {
	n, err := c.out.Read(p)
	if err != nil && n == 0 && errors.Is(err, syscall.ERROR_BROKEN_PIPE) {
		err = io.EOF
	}
	return n, err
}

func (c *Console) Write(p []byte) (int, error) { return c.in.Write(p) }

// Pid returns the child's process ID.
func (c *Console) Pid() int { return c.pid }

// Resize changes the console size.
func (c *Console) Resize(cols, rows uint16) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.hpc == 0 {
		return errors.New("console is closed")
	}
	if hr, _, _ := procResizePseudoConsole.Call(c.hpc, coord(cols, rows)); hr != 0 {
		return syscall.Errno(hr)
	}
	return nil
}

func (c *Console) closeConsole() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed && c.hpc != 0 {
		procClosePseudoConsole.Call(c.hpc)
	}
	c.closed = true
}

// CloseConsole closes the pseudo console: attached processes get
// CTRL_CLOSE_EVENT and the output pipe reaches EOF. Safe to call twice.
func (c *Console) CloseConsole() { c.closeConsole() }

// Wait blocks until the child exits, then closes the pseudo console so that
// Read returns EOF. It returns the exit code.
func (c *Console) Wait() (int, error) {
	if _, err := syscall.WaitForSingleObject(c.process, syscall.INFINITE); err != nil {
		return -1, err
	}
	var code uint32
	if err := syscall.GetExitCodeProcess(c.process, &code); err != nil {
		return -1, err
	}
	c.closeConsole()
	return int(code), nil
}

// Terminate ends the child and all its descendants.
func (c *Console) Terminate() error {
	if c.job != 0 {
		if ok, _, _ := procTerminateJobObject.Call(uintptr(c.job), 1); ok != 0 {
			return nil
		}
	}
	return syscall.TerminateProcess(c.process, 1)
}

// Close releases the console, pipes and handles. Call it after Wait.
func (c *Console) Close() error {
	c.closeConsole()
	c.in.Close()
	err := c.out.Close()
	c.doneOnce.Do(func() {
		syscall.CloseHandle(c.process)
		if c.job != 0 {
			syscall.CloseHandle(c.job) // kill-on-close ends stray descendants
		}
	})
	return err
}

// ---------- local console (attach client) ----------

func handle(f *os.File) syscall.Handle { return syscall.Handle(f.Fd()) }

// IsTerminal reports whether f is a console.
func IsTerminal(f *os.File) bool {
	var m uint32
	return syscall.GetConsoleMode(handle(f), &m) == nil
}

func setConsoleMode(h syscall.Handle, m uint32) error {
	if ok, _, e := procSetConsoleMode.Call(uintptr(h), uintptr(m)); ok == 0 {
		return e
	}
	return nil
}

type smallRect struct{ Left, Top, Right, Bottom int16 }

type screenBufferInfo struct {
	Size              [2]int16
	CursorPosition    [2]int16
	Attributes        uint16
	Window            smallRect
	MaximumWindowSize [2]int16
}

// GetSize returns the visible size of a console screen buffer.
func GetSize(f *os.File) (cols, rows uint16, err error) {
	var info screenBufferInfo
	if ok, _, e := procGetConsoleScreenBufferInfo.Call(uintptr(handle(f)), uintptr(unsafe.Pointer(&info))); ok == 0 {
		return 0, 0, e
	}
	return uint16(info.Window.Right - info.Window.Left + 1), uint16(info.Window.Bottom - info.Window.Top + 1), nil
}

// MakeRaw puts the console input f (stdin) into raw VT input mode, and
// turns on VT processing for stdout. It returns a restore func.
func MakeRaw(f *os.File) (func(), error) {
	in := handle(f)
	var oldIn uint32
	if err := syscall.GetConsoleMode(in, &oldIn); err != nil {
		return nil, err
	}
	raw := oldIn&^(enableEchoInput|enableLineInput|enableProcessedInput) | enableVirtualTerminalInput
	if err := setConsoleMode(in, raw); err != nil {
		return nil, err
	}
	out := handle(os.Stdout)
	var oldOut uint32
	outOK := syscall.GetConsoleMode(out, &oldOut) == nil
	if outOK {
		_ = setConsoleMode(out, oldOut|enableVirtualTerminalProcessing)
	}
	return func() {
		_ = setConsoleMode(in, oldIn)
		if outOK {
			_ = setConsoleMode(out, oldOut)
		}
	}, nil
}

// InputReader returns a reader for terminal input. On Windows it reads the
// console with ReadConsoleW, so that control bytes such as Ctrl-Z (which
// os.File drops) reach the session. For a non-console f it returns f.
func InputReader(f *os.File) io.Reader {
	if !IsTerminal(f) {
		return f
	}
	return &consoleReader{h: handle(f)}
}

type consoleReader struct {
	h       syscall.Handle
	pending []byte
	hi      uint16 // high surrogate waiting for its pair
}

func (r *consoleReader) Read(p []byte) (int, error) {
	for len(r.pending) == 0 {
		var buf [512]uint16
		var n uint32
		if err := syscall.ReadConsole(r.h, &buf[0], uint32(len(buf)), &n, nil); err != nil {
			return 0, err
		}
		if n == 0 {
			return 0, io.EOF
		}
		for _, u := range buf[:n] {
			switch {
			case utf16.IsSurrogate(rune(u)) && u < 0xdc00:
				r.hi = u
				continue
			case utf16.IsSurrogate(rune(u)) && r.hi != 0:
				r.pending = utf8.AppendRune(r.pending, utf16.DecodeRune(rune(r.hi), rune(u)))
			default:
				r.pending = utf8.AppendRune(r.pending, rune(u))
			}
			r.hi = 0
		}
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}
