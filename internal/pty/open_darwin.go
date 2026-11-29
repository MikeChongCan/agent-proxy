package pty

import (
	"bytes"
	"os"
	"syscall"
	"unsafe"
)

const (
	ioctlGetTermios = syscall.TIOCGETA
	ioctlSetTermios = syscall.TIOCSETA
)

func open() (*os.File, *os.File, error) {
	fd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	fail := func(e error) (*os.File, *os.File, error) { syscall.Close(fd); return nil, nil, e }
	if err := ioctl(uintptr(fd), syscall.TIOCPTYGRANT, 0); err != nil {
		return fail(err)
	}
	if err := ioctl(uintptr(fd), syscall.TIOCPTYUNLK, 0); err != nil {
		return fail(err)
	}
	buf := make([]byte, 128)
	if err := ioctl(uintptr(fd), syscall.TIOCPTYGNAME, uintptr(unsafe.Pointer(&buf[0]))); err != nil {
		return fail(err)
	}
	if i := bytes.IndexByte(buf, 0); i >= 0 {
		buf = buf[:i]
	}
	master := os.NewFile(uintptr(fd), "/dev/ptmx")
	slave, err := os.OpenFile(string(buf), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	return master, slave, nil
}
