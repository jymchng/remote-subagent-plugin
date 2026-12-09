//go:build linux

package inventory

import "syscall"

// diskUsage on Linux uses the fragment size (f_frsize), the unit f_blocks is counted in,
// as df does. Free is f_bavail (what an unprivileged user can use).
func diskUsage(dir string) (total, free uint64, ok bool) {
	dir, ok = existingDir(dir)
	if !ok {
		return 0, 0, false
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, false
	}
	bs := uint64(st.Frsize)
	if bs == 0 {
		bs = uint64(st.Bsize)
	}
	return uint64(st.Blocks) * bs, uint64(st.Bavail) * bs, true
}
