package migrate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// rollback restores the v1 files from backup-v1 byte for byte and removes only the Go files
// that migrate created and that still have the hash recorded at creation.
func rollback(_ context.Context, o *Options) error {
	out, home := o.Out, o.Home

	if o.DaemonRunning(home) {
		return fail(ExitGeneric, "the Go daemon is running (it answers on %s). Run `rsap down` first, then `rsap migrate --rollback` again. Rollback never stops anything itself", filepath.Join(home, "rsapd.sock"))
	}
	rec, rerr := readRecord(home)
	if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return fail(ExitGeneric, "cannot read %s: %v", filepath.Join(home, RecordFile), rerr)
	}
	man, merr := readManifest(home)
	if merr != nil {
		if errors.Is(merr, os.ErrNotExist) {
			return fail(ExitNotFound, "nothing to roll back: %s has no backup (%s/%s). Was `rsap migrate` run here?", home, BackupDir, manifestFile)
		}
		return fail(ExitGeneric, "cannot read the backup manifest: %v", merr)
	}

	// restore plan: which v1 files differ from the backup
	type action struct {
		e      manifestEntry
		reason string
	}
	var restore []action
	for _, e := range man {
		cur := filepath.Join(home, e.Path)
		st, err := os.Lstat(cur)
		switch e.Kind {
		case "dir":
			if err != nil || !st.IsDir() {
				restore = append(restore, action{e, "missing"})
			}
		case "symlink":
			t, lerr := os.Readlink(cur)
			if err != nil || lerr != nil || t != e.Target {
				restore = append(restore, action{e, "missing or changed"})
			}
		case "file":
			if err != nil {
				restore = append(restore, action{e, "missing"})
			} else if h, herr := fileSHA(cur); herr != nil || h != e.SHA256 {
				restore = append(restore, action{e, "differs from the backup"})
			}
		}
	}

	// removal plan: only what migrate created and is unchanged
	var remove []Created
	var kept []string
	var gone []string
	if rec != nil {
		for _, c := range rec.Created {
			p := filepath.Join(home, c.Path)
			h, err := fileSHA(p)
			switch {
			case errors.Is(err, os.ErrNotExist):
				gone = append(gone, c.Path)
			case err != nil:
				kept = append(kept, c.Path+" (unreadable: "+err.Error()+")")
			case h != c.SHA256:
				kept = append(kept, c.Path+" (modified since migrate)")
			default:
				remove = append(remove, c)
			}
		}
	}

	fmt.Fprintf(out, "rollback of the v1 -> Go migration in %s\n", home)
	fmt.Fprintf(out, "\nrestore from %s:\n", filepath.Join(home, BackupDir))
	if len(restore) == 0 {
		fmt.Fprintln(out, "  every v1 file already matches the backup")
	}
	for _, a := range restore {
		fmt.Fprintf(out, "  %s (%s)\n", filepath.Join(home, a.e.Path), a.reason)
	}
	fmt.Fprintln(out, "\nremove (created by migrate, unchanged since):")
	if len(remove) == 0 {
		fmt.Fprintln(out, "  nothing")
	}
	for _, c := range remove {
		fmt.Fprintf(out, "  %s\n", filepath.Join(home, c.Path))
	}
	if rec != nil {
		fmt.Fprintf(out, "  %s\n", filepath.Join(home, RecordFile))
	}
	if len(kept) > 0 {
		fmt.Fprintln(out, "\nLEFT IN PLACE (not removed, you changed them or they could not be checked):")
		for _, k := range kept {
			fmt.Fprintf(out, "  %s\n", filepath.Join(home, k))
		}
	}
	if o.DryRun {
		fmt.Fprintln(out, "\ndry run: nothing was changed.")
		return nil
	}
	if o.Confirm != nil {
		if err := o.Confirm(); err != nil {
			return err
		}
	}

	// restore
	for _, a := range restore {
		e := a.e
		dst := filepath.Join(home, e.Path)
		src := filepath.Join(home, BackupDir, e.Path)
		switch e.Kind {
		case "dir":
			if err := os.MkdirAll(dst, e.Mode); err != nil {
				return fail(ExitGeneric, "restoring %s: %v", dst, err)
			}
		case "symlink":
			os.Remove(dst)
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return fail(ExitGeneric, "restoring %s: %v", dst, err)
			}
			if err := os.Symlink(e.Target, dst); err != nil {
				return fail(ExitGeneric, "restoring %s: %v", dst, err)
			}
		case "file":
			if _, err := copyFile(src, dst, e.Mode); err != nil {
				return fail(ExitGeneric, "restoring %s from the backup: %v", dst, err)
			}
		}
	}
	// remove the created files
	for _, c := range remove {
		if err := os.Remove(filepath.Join(home, c.Path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fail(ExitGeneric, "removing %s: %v", filepath.Join(home, c.Path), err)
		}
	}
	// remove directories migrate created, only when empty (os.Remove refuses otherwise)
	if rec != nil {
		dirs := append([]string(nil), rec.CreatedDirs...)
		sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
		for _, d := range dirs {
			if err := os.Remove(filepath.Join(home, d)); err == nil {
				continue
			}
			if _, err := os.Stat(filepath.Join(home, d)); err == nil {
				kept = append(kept, d+"/ (not empty)")
			}
		}
		if err := os.Remove(filepath.Join(home, RecordFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fail(ExitGeneric, "removing %s: %v", RecordFile, err)
		}
	}
	// keep the backup, but out of the way so a later `rsap migrate` is not refused
	kept2 := moveBackupAside(home)

	fmt.Fprintln(out, "\nrolled back. The v1 files are restored byte for byte.")
	if kept2 != "" {
		fmt.Fprintf(out, "The backup was kept as %s.\n", kept2)
	}
	if len(kept) > 0 {
		fmt.Fprintln(out, "Left in place because they are not (or no longer) what migrate wrote:")
		for _, k := range kept {
			fmt.Fprintf(out, "  %s\n", filepath.Join(home, k))
		}
		fmt.Fprintln(out, "Remove them yourself if you want a clean v1 state; `rsap migrate` will refuse while pki/ or mesh.json exist.")
	}
	if len(gone) > 0 {
		fmt.Fprintf(out, "Already absent: %s\n", strings.Join(gone, ", "))
	}
	fmt.Fprintln(out, "\nRestart the Python daemons with the v1 launcher (nothing was started for you):")
	roles := []string{"local", "remote"}
	if rec != nil && len(rec.V1Roles) > 0 {
		roles = rec.V1Roles
	}
	for _, r := range roles {
		fmt.Fprintf(out, "  %s/plugin/bin/rsap up %s      # or: python3 -m rsap up %s from the v1 checkout\n", home, r, r)
	}
	return nil
}

// moveBackupAside renames backup-v1 to backup-v1.rolled-back[.N] and returns the new path.
func moveBackupAside(home string) string {
	src := filepath.Join(home, BackupDir)
	for i := 0; i < 1000; i++ {
		dst := src + ".rolled-back"
		if i > 0 {
			dst = fmt.Sprintf("%s.%d", dst, i)
		}
		if exists(dst) {
			continue
		}
		if err := os.Rename(src, dst); err != nil {
			return ""
		}
		return dst
	}
	return ""
}
