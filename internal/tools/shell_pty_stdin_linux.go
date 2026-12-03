//go:build linux

package tools

import (
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// foregroundReadingTTY reports whether a process in the PTY's foreground
// process group is blocked in read(2) on a terminal. That is the signature
// of a command waiting for stdin (`cat`, `grep pat` with no file, `read x`)
// even when it has printed nothing and left echo and canonical mode on.
func foregroundReadingTTY(ptmx *os.File) bool {
	if ptmx == nil {
		return false
	}
	rawConn, err := ptmx.SyscallConn()
	if err != nil {
		return false
	}
	pgrp := -1
	if err := rawConn.Control(func(fd uintptr) {
		if v, err := unix.IoctlGetInt(int(fd), unix.TIOCGPGRP); err == nil {
			pgrp = v
		}
	}); err != nil || pgrp <= 0 {
		return false
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		if processGroupOf(pid) != pgrp {
			continue
		}
		if blockedInTTYRead(pid) {
			return true
		}
	}
	return false
}

func processGroupOf(pid int) int {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return -1
	}
	// The command name may contain spaces; fields resume after the last ')'.
	s := string(data)
	idx := strings.LastIndexByte(s, ')')
	if idx < 0 {
		return -1
	}
	fields := strings.Fields(s[idx+1:])
	// fields[0]=state, [1]=ppid, [2]=pgrp
	if len(fields) < 3 {
		return -1
	}
	pgrp, err := strconv.Atoi(fields[2])
	if err != nil {
		return -1
	}
	return pgrp
}

// readsFirstFD reports whether the syscall blocks reading from the file
// descriptor passed as its first argument. Besides read(2), coreutils cat
// (9.x) waits on stdin in splice(2), and readv(2) is its vectored form.
func readsFirstFD(nr int64) bool {
	switch nr {
	case unix.SYS_READ, unix.SYS_READV, unix.SYS_SPLICE:
		return true
	}
	return false
}

func blockedInTTYRead(pid int) bool {
	base := "/proc/" + strconv.Itoa(pid)
	data, err := os.ReadFile(base + "/syscall")
	if err != nil {
		return false
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return false
	}
	nr, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || !readsFirstFD(nr) {
		return false
	}
	fd, err := strconv.ParseInt(strings.TrimPrefix(fields[1], "0x"), 16, 64)
	if err != nil {
		return false
	}
	target, err := os.Readlink(base + "/fd/" + strconv.FormatInt(fd, 10))
	if err != nil {
		return false
	}
	return strings.HasPrefix(target, "/dev/pts/") || strings.HasPrefix(target, "/dev/tty")
}
