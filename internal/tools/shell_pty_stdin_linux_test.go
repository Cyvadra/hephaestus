//go:build linux

package tools

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestReadsFirstFD(t *testing.T) {
	for name, tc := range map[string]struct {
		nr   int64
		want bool
	}{
		"read":   {unix.SYS_READ, true},
		"readv":  {unix.SYS_READV, true},
		"splice": {unix.SYS_SPLICE, true}, // coreutils cat waits on stdin here
		"write":  {unix.SYS_WRITE, false},
		"futex":  {unix.SYS_FUTEX, false},
	} {
		if got := readsFirstFD(tc.nr); got != tc.want {
			t.Errorf("%s (%d): got %v, want %v", name, tc.nr, got, tc.want)
		}
	}
}
