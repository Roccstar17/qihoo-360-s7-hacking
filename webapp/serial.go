package main

import (
	"os"
	"syscall"
	"unsafe"
)

// Linux ARM64 termios ioctl constants
const (
	ioctlTCGETS = 0x5401
	ioctlTCSETS = 0x5402

	cB115200 = 0x1002
	cCS8     = 0x0030
	cCREAD   = 0x0080
	cCLOCAL  = 0x0800
)

type termios struct {
	Iflag  uint32
	Oflag  uint32
	Cflag  uint32
	Lflag  uint32
	Line   uint8
	Cc     [19]uint8
	Ispeed uint32
	Ospeed uint32
}

func openSerial115200(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	var t termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), ioctlTCGETS, uintptr(unsafe.Pointer(&t)))
	if errno != 0 {
		f.Close()
		return nil, errno
	}
	t.Iflag = 0
	t.Oflag = 0
	t.Lflag = 0
	t.Cflag = cCS8 | cCREAD | cCLOCAL | cB115200
	t.Ispeed = cB115200
	t.Ospeed = cB115200
	t.Cc[6] = 1 // VMIN = 1
	t.Cc[5] = 0 // VTIME = 0

	_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), ioctlTCSETS, uintptr(unsafe.Pointer(&t)))
	if errno != 0 {
		f.Close()
		return nil, errno
	}
	return f, nil
}
