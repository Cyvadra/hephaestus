//go:build darwin || freebsd || openbsd || netbsd || dragonfly

package tools

import "golang.org/x/sys/unix"

func getPTYTermios(fd int) (*unix.Termios, error) {
	return unix.IoctlGetTermios(fd, unix.TIOCGETA)
}
