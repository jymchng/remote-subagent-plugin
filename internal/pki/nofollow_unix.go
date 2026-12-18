//go:build unix

package pki

import "syscall"

// oNoFollow makes readKeyFile refuse a symlink in place of a key file.
const oNoFollow = syscall.O_NOFOLLOW
