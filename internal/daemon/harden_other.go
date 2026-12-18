//go:build !linux

package daemon

// Harden is a no-op where PR_SET_DUMPABLE and Linux capabilities do not exist. On macOS the
// launchd agent runs the daemon as the logged-in user; core dumps are off by default there.
func Harden() []string { return nil }

func dumpable() (int, error) { return -1, nil }
