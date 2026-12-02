//go:build windows

package tools

import (
	"errors"
	"os"
	"os/exec"
)

var errPTYUnsupported = errors.New("pty unsupported on windows")

func startPTY(*exec.Cmd) (*os.File, error) {
	return nil, errPTYUnsupported
}

func isPTYEOF(error) bool {
	return false
}

func inspectPTYMode(*os.File) (echoOff bool, nonCanonical bool) {
	return false, false
}
