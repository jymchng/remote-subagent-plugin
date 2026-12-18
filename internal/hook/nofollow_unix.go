//go:build unix

package hook

import "syscall"

// oNoFollow makes OpenFile refuse a symlink in place of the hook token.
const oNoFollow = syscall.O_NOFOLLOW
