//go:build unix

package audit

import "syscall"

// oNoFollow makes OpenFile refuse a symlink in place of the audit file.
const oNoFollow = syscall.O_NOFOLLOW
