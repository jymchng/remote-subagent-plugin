package migrate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// nonEmptyDir reports whether p exists and is not an empty directory. A regular file at p
// also counts: it is in the way of a backup directory.
func nonEmptyDir(p string) bool {
	st, err := os.Lstat(p)
	if err != nil {
		return false
	}
	if !st.IsDir() {
		return true
	}
	ents, err := os.ReadDir(p)
	return err != nil || len(ents) > 0
}

func fileSHA(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// manifestEntry describes one backed-up item. Kind is "file", "dir" or "symlink".
type manifestEntry struct {
	Path   string      `json:"path"` // relative to Home
	Kind   string      `json:"kind"`
	Mode   fs.FileMode `json:"mode"`
	SHA256 string      `json:"sha256,omitempty"`
	Target string      `json:"target,omitempty"`
}

// makeBackup copies entries (relative to home) into home/backup-v1 and writes MANIFEST.json.
// It never modifies the originals.
func makeBackup(home string, entries []string) error {
	root := filepath.Join(home, BackupDir)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	var man []manifestEntry
	for _, e := range entries {
		src := filepath.Join(home, e)
		err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(home, p)
			dst := filepath.Join(root, rel)
			info, err := d.Info()
			if err != nil {
				return err
			}
			switch {
			case d.Type()&fs.ModeSymlink != 0:
				t, err := os.Readlink(p)
				if err != nil {
					return err
				}
				if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
					return err
				}
				if err := os.Symlink(t, dst); err != nil {
					return err
				}
				man = append(man, manifestEntry{Path: rel, Kind: "symlink", Target: t})
			case d.IsDir():
				if err := os.MkdirAll(dst, 0o700); err != nil {
					return err
				}
				man = append(man, manifestEntry{Path: rel, Kind: "dir", Mode: info.Mode().Perm()})
			case info.Mode().IsRegular():
				h, err := copyFile(p, dst, info.Mode().Perm())
				if err != nil {
					return err
				}
				man = append(man, manifestEntry{Path: rel, Kind: "file", Mode: info.Mode().Perm(), SHA256: h})
			default:
				// sockets, fifos and the like are runtime state: skipped
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	sort.Slice(man, func(i, j int) bool { return man[i].Path < man[j].Path })
	b, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(root, manifestFile), append(b, '\n'), 0o600)
}

// copyFile copies src to dst with the given mode and returns the SHA-256 of the content.
func copyFile(src, dst string, perm os.FileMode) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), in); err != nil {
		out.Close()
		return "", err
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(dst, perm); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func readManifest(home string) ([]manifestEntry, error) {
	b, err := os.ReadFile(filepath.Join(home, BackupDir, manifestFile))
	if err != nil {
		return nil, err
	}
	var m []manifestEntry
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", manifestFile, err)
	}
	return m, nil
}
