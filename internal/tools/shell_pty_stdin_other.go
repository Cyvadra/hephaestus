//go:build !linux

package tools

import "os"

// foregroundReadingTTY is only implemented on Linux, where /proc exposes the
// blocked syscall. Elsewhere a silent stdin read still runs to the timeout.
func foregroundReadingTTY(*os.File) bool {
	return false
}
