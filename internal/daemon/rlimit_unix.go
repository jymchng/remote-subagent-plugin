//go:build unix

package daemon

import (
	"runtime"
	"syscall"
)

// darwinOpenMax is OPEN_MAX: macOS refuses a soft RLIMIT_NOFILE above it even when the hard
// limit is "unlimited".
const darwinOpenMax = 10240

// RaiseNoFile raises the RLIMIT_NOFILE soft limit to at least WantNoFile, or to the hard limit
// when that is lower (P19-R9). It never lowers a limit. Go itself already raises the soft limit
// to the hard one at start on most systems; this makes the result explicit and reportable.
func RaiseNoFile() (NoFileLimit, error) {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		return NoFileLimit{}, err
	}
	l := NoFileLimit{Soft: uint64(rl.Cur), Hard: uint64(rl.Max)}
	want := uint64(WantNoFile)
	if l.Soft >= want {
		return l, nil
	}
	target := want
	if l.Hard < target {
		target = l.Hard
	}
	if runtime.GOOS == "darwin" && target > darwinOpenMax {
		target = darwinOpenMax
	}
	if target <= l.Soft {
		return l, nil
	}
	rl.Cur = target
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		return l, err
	}
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		return l, err
	}
	return NoFileLimit{Soft: uint64(rl.Cur), Hard: uint64(rl.Max), Raised: uint64(rl.Cur) != l.Soft}, nil
}
