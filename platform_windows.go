//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/MikeChongCan/fleet-central/internal/pty"
)

// ptyProc is a child process on a ConPTY.
type ptyProc struct {
	*pty.Console
}

func startProc(argv []string, dir string, env []string, cols, rows uint16) (*ptyProc, error) {
	c, err := pty.StartConsole(argv, dir, env, cols, rows)
	if err != nil {
		return nil, err
	}
	return &ptyProc{Console: c}, nil
}

// Signal maps unix signals to ConPTY actions:
// INT writes Ctrl-C (0x03) to the input (GenerateConsoleCtrlEvent is not
// reliable under ConPTY); HUP, TERM and QUIT close the pseudo console, which
// sends CTRL_CLOSE_EVENT; KILL ends the whole process tree (job object).
func (p *ptyProc) Signal(sig syscall.Signal) error {
	switch sig {
	case syscall.SIGINT:
		_, err := p.Console.Write([]byte{0x03})
		return err
	case syscall.SIGHUP, syscall.SIGTERM, syscall.SIGQUIT:
		go p.Console.CloseConsole() // can block until the output is drained
		return nil
	case syscall.SIGKILL:
		return p.Console.Terminate()
	}
	return fmt.Errorf("signal %v is not supported on Windows", sig)
}

// Wait waits for the child and returns its exit code.
func (p *ptyProc) Wait() int {
	code, err := p.Console.Wait()
	if err != nil {
		return -1
	}
	return code
}

func defaultShell() []string {
	if c := os.Getenv("COMSPEC"); c != "" {
		return []string{c}
	}
	return []string{"cmd.exe"}
}

const (
	createNewProcessGroup  = 0x00000200
	detachedProcess        = 0x00000008
	createBreakawayFromJob = 0x01000000
)

// startDetached starts the daemon without a console, in its own process
// group, logging to lf. It first tries to leave the caller's job object (an
// ssh session or a terminal can kill its job on exit); if the job forbids
// that, it starts the daemon inside the job.
func startDetached(args []string, lf *os.File) error {
	var err error
	for _, flags := range []uint32{createNewProcessGroup | detachedProcess | createBreakawayFromJob, createNewProcessGroup | detachedProcess} {
		cmd := exec.Command(selfPath(), args...)
		cmd.Stdout, cmd.Stderr = lf, lf
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags, HideWindow: true}
		if err = cmd.Start(); err == nil {
			return cmd.Process.Release()
		}
	}
	return err
}

// watchResize polls the console size (Windows has no SIGWINCH).
func watchResize(fn func()) {
	go func() {
		c0, r0, _ := pty.GetSize(os.Stdout)
		for range time.Tick(250 * time.Millisecond) {
			c, r, err := pty.GetSize(os.Stdout)
			if err != nil || (c == c0 && r == r0) {
				continue
			}
			c0, r0 = c, r
			fn()
		}
	}()
}
