//go:build !linux

package discover

import (
	"errors"
	"os"
	"syscall"
)

// Without /proc (Darwin) the start time and the executable cannot be read without cgo or
// ps, so the (pid, start time) and "is claude" checks are skipped: a session counts as
// live when the pid exists and the messaging socket accepts a connection. This is weaker
// than P10-R2 and is recorded as a deviation.
func procStartTicks(procRoot string, pid int) (uint64, error) { return 0, errUnsupported }

func procIsClaude(procRoot string, pid int) bool { return true }

func pidAlive(procRoot string, pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = p.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}
