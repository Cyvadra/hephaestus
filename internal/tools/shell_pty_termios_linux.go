//go:build linux

package tools

import "golang.org/x/sys/unix"

func getPTYTermios(fd int) (*unix.Termios, error) {
	return unix.IoctlGetTermios(fd, unix.TCGETS)
}
