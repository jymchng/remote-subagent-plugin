//go:build unix && !linux

package inventory

import "syscall"

// diskUsage returns total and free (available to unprivileged users, like df "Avail")
// bytes of the filesystem holding dir. If dir does not exist yet, the nearest existing
// parent is measured, since that is where it will be created.
func diskUsage(dir string) (total, free uint64, ok bool) {
	dir, ok = existingDir(dir)
	if !ok {
		return 0, 0, false
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, false
	}
	bs := uint64(st.Bsize)
	return uint64(st.Blocks) * bs, uint64(st.Bavail) * bs, true
}
