package daemon

import (
	"errors"
	"fmt"
	"syscall"
)

// WantNoFile is the open-file limit the daemon asks for at start (P19-R9): enough for the
// 10,000-session target (a messaging socket and a peer socket each) with room to spare.
const WantNoFile = 65536

// NoFileLimit reports the RLIMIT_NOFILE soft and hard limits after RaiseNoFile.
type NoFileLimit struct {
	Soft, Hard uint64
	Raised     bool // the soft limit was changed by this call
}

func (l NoFileLimit) String() string {
	return fmt.Sprintf("open files: soft %d, hard %d", l.Soft, l.Hard)
}

// Enough reports whether the soft limit reaches WantNoFile.
func (l NoFileLimit) Enough() bool { return l.Soft >= WantNoFile }

// ErrResourceExhausted is the stable error for a request refused because a process or system
// limit (open files, memory) was hit (P19-R9: degrade with resource_exhausted, never crash).
var ErrResourceExhausted = errors.New("resource_exhausted")

// IsResourceExhausted reports whether err means a process or system resource limit was hit:
// too many open files (EMFILE, ENFILE), no buffer space (ENOBUFS) or no memory (ENOMEM).
func IsResourceExhausted(err error) bool {
	return errors.Is(err, ErrResourceExhausted) || errors.Is(err, syscall.EMFILE) ||
		errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.ENOBUFS) || errors.Is(err, syscall.ENOMEM)
}
