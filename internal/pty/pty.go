//go:build linux || darwin

// Package pty opens pseudo-terminals and controls local terminals without
// third-party dependencies (Linux + macOS).
package pty

import (
	"io"
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

func ioctl(fd, req, arg uintptr) error {
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, req, arg)
	if e != 0 {
		return e
	}
	return nil
}

func control(f *os.File, fn func(fd uintptr) error) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var ierr error
	if err := rc.Control(func(fd uintptr) { ierr = fn(fd) }); err != nil {
		return err
	}
	return ierr
}

// Start runs cmd attached to a new PTY as its controlling terminal (new
// session, so the child is a process-group leader). Returns the master side.
func Start(cmd *exec.Cmd, cols, rows uint16) (*os.File, error) {
	master, slave, err := open()
	if err != nil {
		return nil, err
	}
	defer slave.Close()
	if cols > 0 && rows > 0 {
		_ = SetSize(master, cols, rows)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
	cmd.SysProcAttr.Setctty = true
	cmd.SysProcAttr.Ctty = 0 // child's fd 0
	if err := cmd.Start(); err != nil {
		master.Close()
		return nil, err
	}
	return master, nil
}

type winsize struct{ Row, Col, X, Y uint16 }

// SetSize sets the window size of a terminal (sends SIGWINCH to its fg group).
func SetSize(f *os.File, cols, rows uint16) error {
	ws := winsize{Row: rows, Col: cols}
	return control(f, func(fd uintptr) error {
		return ioctl(fd, syscall.TIOCSWINSZ, uintptr(unsafe.Pointer(&ws)))
	})
}

// GetSize returns a terminal's window size.
func GetSize(f *os.File) (cols, rows uint16, err error) {
	var ws winsize
	err = control(f, func(fd uintptr) error {
		return ioctl(fd, syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws)))
	})
	return ws.Col, ws.Row, err
}

func getTermios(f *os.File) (*syscall.Termios, error) {
	var t syscall.Termios
	err := control(f, func(fd uintptr) error {
		return ioctl(fd, ioctlGetTermios, uintptr(unsafe.Pointer(&t)))
	})
	return &t, err
}

func setTermios(f *os.File, t *syscall.Termios) error {
	return control(f, func(fd uintptr) error {
		return ioctl(fd, ioctlSetTermios, uintptr(unsafe.Pointer(t)))
	})
}

// IsTerminal reports whether f is a terminal.
func IsTerminal(f *os.File) bool {
	_, err := getTermios(f)
	return err == nil
}

// MakeRaw puts f into raw mode and returns a restore func.
func MakeRaw(f *os.File) (func(), error) {
	old, err := getTermios(f)
	if err != nil {
		return nil, err
	}
	raw := *old
	raw.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	raw.Oflag &^= syscall.OPOST
	raw.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	raw.Cflag &^= syscall.CSIZE | syscall.PARENB
	raw.Cflag |= syscall.CS8
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0
	if err := setTermios(f, &raw); err != nil {
		return nil, err
	}
	return func() { _ = setTermios(f, old) }, nil
}

// InputReader returns a reader for terminal input (f itself on unix).
func InputReader(f *os.File) io.Reader { return f }
