//go:build !unix

package inventory

// diskUsage is unsupported off Unix.
func diskUsage(dir string) (total, free uint64, ok bool) { return 0, 0, false }
