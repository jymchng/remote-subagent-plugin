//go:build linux

package daemon

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// Process hardening (PRD-22 P22-R5), Linux.
//
//   - PR_SET_DUMPABLE=0: no core dump of the daemon (it holds the machine key, the hook token and,
//     on the founder, the CA key), and another process of the same user cannot ptrace it or read its
//     memory through /proc/<pid>/mem. The flag is not inherited across execve, so `claude` sessions
//     the daemon starts are unaffected.
//   - Ambient capabilities are cleared so no child inherits one, and a daemon that was started with
//     capabilities while not root (file capabilities, a misconfigured service) drops them all: it
//     needs none. The daemon runs as the invoking user; running as root is reported, not refused.
//
// PR_SET_NO_NEW_PRIVS is deliberately NOT set by the daemon itself: it is inherited by every session
// the daemon starts, and would stop a session from using sudo. The systemd unit sets
// NoNewPrivileges=true, where the operator can see and change it.

const (
	prSetDumpable     = 4  // PR_SET_DUMPABLE
	prGetDumpable     = 3  // PR_GET_DUMPABLE
	prCapAmbient      = 47 // PR_CAP_AMBIENT
	prCapAmbientClear = 4  // PR_CAP_AMBIENT_CLEAR_ALL
	capVersion3       = 0x20080522
)

// Harden applies the process hardening and returns one line per step for the log. Call it once,
// from the daemon process itself (`rsap serve`), before the daemon starts: it changes the whole
// process, so an in-process test daemon must not call it.
func Harden() []string {
	var out []string
	if _, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0); e != 0 {
		out = append(out, "PR_SET_DUMPABLE=0 failed: "+e.Error())
	} else {
		out = append(out, "PR_SET_DUMPABLE=0")
	}
	if _, _, e := syscall.RawSyscall6(syscall.SYS_PRCTL, prCapAmbient, prCapAmbientClear, 0, 0, 0, 0); e != 0 && e != syscall.EINVAL {
		out = append(out, "clearing ambient capabilities failed: "+e.Error())
	}
	if os.Geteuid() == 0 {
		out = append(out, "running as root: RSAP should run as the user whose Claude Code it serves")
		return out
	}
	if eff, err := capEff(); err == nil && eff != 0 {
		if err := dropCaps(); err != nil {
			out = append(out, fmt.Sprintf("dropping capabilities %#x failed: %v", eff, err))
		} else {
			out = append(out, fmt.Sprintf("dropped capabilities %#x", eff))
		}
	}
	return out
}

// dumpable reports PR_GET_DUMPABLE (tests).
func dumpable() (int, error) {
	r, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, prGetDumpable, 0, 0)
	if e != 0 {
		return 0, e
	}
	return int(r), nil
}

// capEff reads the effective capability set from /proc/self/status.
func capEff() (uint64, error) {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, err
	}
	for _, ln := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(ln, "CapEff:"); ok {
			return strconv.ParseUint(strings.TrimSpace(v), 16, 64)
		}
	}
	return 0, fmt.Errorf("no CapEff in /proc/self/status")
}

// dropCaps clears the effective, permitted and inheritable sets of the calling thread's process.
// Go runs goroutines on many threads; capset with pid 0 changes only the calling thread, so it is
// applied through AllThreadsSyscall.
func dropCaps() error {
	hdr := struct {
		version uint32
		pid     int32
	}{capVersion3, 0}
	var data [2]struct{ effective, permitted, inheritable uint32 }
	_, _, e := syscall.AllThreadsSyscall(syscall.SYS_CAPSET, uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0)
	if e != 0 {
		return e
	}
	return nil
}
