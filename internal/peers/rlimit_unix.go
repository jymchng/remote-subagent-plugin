//go:build linux || darwin

package peers

import "syscall"

// raiseNoFile lifts the soft RLIMIT_NOFILE to want (or the hard limit), best effort.
func raiseNoFile(want uint64) {
	var lim syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim) != nil {
		return
	}
	if uint64(lim.Cur) >= want {
		return
	}
	if uint64(lim.Max) < want {
		want = uint64(lim.Max)
	}
	lim.Cur = want
	_ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim)
}
