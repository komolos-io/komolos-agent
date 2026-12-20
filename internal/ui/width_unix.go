//go:build linux || darwin

package ui

import (
	"os"
	"syscall"
	"unsafe"
)

// termWidth is the terminal's column count, or 0 when unknown.
func termWidth(f *os.File) int {
	var ws struct{ rows, cols, x, y uint16 }
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(syscall.TIOCGWINSZ), uintptr(unsafe.Pointer(&ws)))
	if e != 0 {
		return 0
	}
	return int(ws.cols)
}
