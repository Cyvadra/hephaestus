//go:build !windows

package tools

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

var errPTYUnsupported = errors.New("pty unsupported on this platform")

func startPTY(cmd *exec.Cmd) (*os.File, error) {
	return pty.StartWithSize(cmd, &pty.Winsize{
		Rows: 24,
		Cols: 120,
	})
}

// isPTYEOF reports whether a read error from a PTY master represents normal
// slave closure. On Linux, reading from a PTY master returns EIO once all
// slave descriptors are closed.
func isPTYEOF(err error) bool {
	return errors.Is(err, syscall.EIO)
}

// inspectPTYMode inspects the PTY's current termios flags to detect when the
// foreground process has disabled echo (e.g. password prompts) or canonical
// line buffering (e.g. interactive menus, TUIs, or REPLs).
func inspectPTYMode(f *os.File) (echoOff bool, nonCanonical bool) {
	if f == nil {
		return false, false
	}
	rawConn, err := f.SyscallConn()
	if err != nil {
		return false, false
	}
	var termios *unix.Termios
	var ioctlErr error
	if err := rawConn.Control(func(fd uintptr) {
		termios, ioctlErr = getPTYTermios(int(fd))
	}); err != nil || ioctlErr != nil || termios == nil {
		return false, false
	}
	echoOff = (termios.Lflag & unix.ECHO) == 0
	nonCanonical = (termios.Lflag & unix.ICANON) == 0
	return echoOff, nonCanonical
}
