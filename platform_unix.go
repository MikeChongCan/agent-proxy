//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/MikeChongCan/fleet-central/internal/pty"
)

// ptyProc is a child process on a PTY. Read/Write/Close act on the master.
type ptyProc struct {
	*os.File
	cmd *exec.Cmd
}

func startProc(argv []string, dir string, env []string, cols, rows uint16) (*ptyProc, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = env
	f, err := pty.Start(cmd, cols, rows)
	if err != nil {
		return nil, err
	}
	return &ptyProc{File: f, cmd: cmd}, nil
}

func (p *ptyProc) Pid() int {
	if p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

func (p *ptyProc) Resize(cols, rows uint16) error { return pty.SetSize(p.File, cols, rows) }

func (p *ptyProc) Signal(sig syscall.Signal) error {
	if p.cmd.Process == nil {
		return errors.New("no process")
	}
	// negative pid = whole process group (child is a session leader)
	if err := syscall.Kill(-p.cmd.Process.Pid, sig); err != nil {
		return p.cmd.Process.Signal(sig)
	}
	return nil
}

// Wait waits for the child and returns its exit code (128+N for signal N).
func (p *ptyProc) Wait() int {
	err := p.cmd.Wait()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	return -1
}

func defaultShell() []string {
	sh := os.Getenv("SHELL")
	if sh == "" {
		sh = "/bin/sh"
	}
	return []string{sh, "-l"}
}

// startDetached starts the daemon in a new session, logging to lf.
func startDetached(args []string, lf *os.File) error {
	cmd := exec.Command(selfPath(), args...)
	cmd.Stdout, cmd.Stderr = lf, lf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// watchResize calls fn when the local terminal changes size.
func watchResize(fn func()) {
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	go func() {
		for range winch {
			fn()
		}
	}()
}
