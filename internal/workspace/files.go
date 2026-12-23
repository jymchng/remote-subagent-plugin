package workspace

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Files packed from one directory tree. Everything goes through os.Root, so a symbolic link cannot lead a copy out of
// the directory it is confined to, whoever made the link and whenever (P25-R5).

// Packed tells what PackFiles left out.
type Packed struct {
	Files    int      `json:"files"`
	Bytes    int64    `json:"bytes"`
	Excluded []string `json:"excluded,omitempty"` // by name
	Skipped  []string `json:"skipped,omitempty"`  // links that lead outside, sockets, devices
}

// LocalPath checks a path in a session's directory.
func LocalPath(p string) (string, error) {
	if p == "" {
		p = "."
	}
	if !filepath.IsLocal(p) {
		return "", Errorf(CodeBadPath, "%q is not a path inside the session's working directory: use a relative path without \"..\"", p)
	}
	return filepath.Clean(p), nil
}

func pathErr(root, name string, err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Errorf(CodeBadPath, "%s does not exist in %s", name, root)
	case strings.Contains(err.Error(), "escapes"):
		return Errorf(CodeBadPath, "%s leads out of %s", name, root)
	}
	return Errorf(CodeFailed, "%v", err)
}

// PackFiles writes name, a file or directory under dir, to w as a compressed archive whose only top entry is as. A
// file named itself is sent whatever its name; exclude applies inside directories.
func PackFiles(dir, name, as string, x Excluder, maxBytes int64, w io.Writer) (out Packed, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return out, Errorf(CodeBadPath, "%v", err)
	}
	defer root.Close()
	st, err := root.Stat(name)
	if err != nil {
		return out, pathErr(dir, name, err)
	}
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	file := func(p, to string) error {
		f, err := root.Open(p)
		if err != nil {
			return pathErr(dir, p, err)
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		if out.Bytes += fi.Size(); out.Bytes > maxBytes {
			return Errorf(CodeTooLarge, "%s is larger than workspace.max_bytes (%s); it was cut off at %s", name, Size(maxBytes), p)
		}
		out.Files++
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: to, Size: fi.Size(), Mode: int64(fi.Mode().Perm()), ModTime: fi.ModTime()}); err != nil {
			return err
		}
		n, err := io.Copy(tw, io.LimitReader(f, fi.Size()))
		if err == nil && n < fi.Size() {
			return Errorf(CodeFailed, "%s became shorter while it was read", p)
		}
		return err
	}
	if st.Mode().IsRegular() {
		err = file(name, as)
	} else if !st.IsDir() {
		return out, Errorf(CodeBadPath, "%s is neither a file nor a directory", name)
	} else {
		sub, serr := root.OpenRoot(name) // follows a link that stays inside
		if serr != nil {
			return out, pathErr(dir, name, serr)
		}
		defer sub.Close()
		root = sub
		err = fs.WalkDir(sub.FS(), ".", func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			to := path.Join(as, p)
			if p != "." && x.Match(p) {
				out.Excluded = append(out.Excluded, p)
				if e.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			fi, err := e.Info()
			if err != nil {
				return err
			}
			switch {
			case e.IsDir():
				return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: to + "/", Mode: int64(fi.Mode().Perm()), ModTime: fi.ModTime()})
			case fi.Mode().IsRegular():
				return file(p, to)
			case fi.Mode()&fs.ModeSymlink != 0:
				target, err := sub.Readlink(p)
				if err != nil {
					return err
				}
				if linkInside(p, target) {
					return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: to, Linkname: target, ModTime: fi.ModTime()})
				}
			}
			out.Skipped = append(out.Skipped, p)
			return nil
		})
	}
	if err != nil {
		var e *Error
		if errors.As(err, &e) {
			return out, e
		}
		return out, Errorf(CodeFailed, "%v", err)
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		return out, Errorf(CodeFailed, "%v", err)
	}
	return out, nil
}

// linkInside: the link at p, in a tree that is copied whole, points into that tree.
func linkInside(p, target string) bool {
	return target != "" && !path.IsAbs(target) && filepath.IsLocal(path.Join(path.Dir(p), target))
}

// UnpackFiles writes the archive under dir. Its top entry is renamed to as. It replaces files that exist.
func UnpackFiles(r io.Reader, dir, as string, maxBytes int64) (out Packed, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return out, Errorf(CodeBadPath, "%v", err)
	}
	defer root.Close()
	defer func() {
		var e *Error
		if err != nil && !errors.As(err, &e) {
			err = pathErr(dir, as, err)
		}
	}()
	gz, err := gzip.NewReader(r)
	if err != nil {
		return out, Errorf(CodeTransfer, "the archive is damaged: %v", err)
	}
	type stamp struct {
		name string
		mode fs.FileMode
		at   time.Time
	}
	var dirs []stamp
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return out, Errorf(CodeTransfer, "the archive is damaged: %v", err)
		}
		_, rest, _ := strings.Cut(strings.TrimSuffix(h.Name, "/"), "/")
		name := path.Join(as, rest)
		if !filepath.IsLocal(name) || rest != "" && !filepath.IsLocal(rest) {
			return out, Errorf(CodeBadPath, "the archive holds the path %q", h.Name)
		}
		perm := fs.FileMode(h.Mode).Perm()
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o755); err != nil {
				return out, err
			}
			dirs = append(dirs, stamp{name, perm, h.ModTime})
		case tar.TypeReg:
			if out.Bytes += h.Size; out.Bytes > maxBytes {
				return out, Errorf(CodeTooLarge, "the files are larger than workspace.max_bytes (%s)", Size(maxBytes))
			}
			if err := writeFile(root, name, tr, perm); err != nil {
				return out, err
			}
			_ = root.Chtimes(name, h.ModTime, h.ModTime)
			out.Files++
		case tar.TypeSymlink:
			if !linkInside(rest, h.Linkname) {
				out.Skipped = append(out.Skipped, rest)
				continue
			}
			_ = root.Remove(name)
			if err := root.Symlink(h.Linkname, name); err != nil {
				return out, err
			}
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- { // last, so that a directory without write permission can be filled
		_ = root.Chmod(dirs[i].name, dirs[i].mode|0o700)
		_ = root.Chtimes(dirs[i].name, dirs[i].at, dirs[i].at)
	}
	return out, nil
}

// writeFile replaces name in one step, so a session never reads half a file, and never writes through a link.
func writeFile(root *os.Root, name string, r io.Reader, perm fs.FileMode) error {
	if st, err := root.Lstat(name); err == nil && st.IsDir() {
		return Errorf(CodeBadPath, "%s is a directory there", name)
	}
	tmp := path.Join(path.Dir(name), ".rsap-"+Nonce()[:8])
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	if cerr := f.Chmod(perm); err == nil {
		err = cerr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = root.Rename(tmp, name)
	}
	if err != nil {
		_ = root.Remove(tmp)
	}
	return err
}

// Destination decides where a copy goes, as cp does: into to when that is a directory, else to the name to.
func Destination(dir, to, base string) (as string, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", Errorf(CodeBadPath, "%v", err)
	}
	defer root.Close()
	st, err := root.Stat(to)
	switch {
	case err == nil && st.IsDir():
		return path.Join(filepath.ToSlash(to), base), nil
	case err == nil:
		return filepath.ToSlash(to), nil
	case !errors.Is(err, fs.ErrNotExist):
		return "", pathErr(dir, to, err)
	case strings.HasSuffix(to, "/"):
		return "", Errorf(CodeBadPath, "the directory %s does not exist in %s", to, dir)
	}
	if st, err := root.Stat(path.Dir(filepath.ToSlash(to))); err != nil {
		return "", pathErr(dir, path.Dir(to), err)
	} else if !st.IsDir() {
		return "", Errorf(CodeBadPath, "%s is not a directory in %s", path.Dir(to), dir)
	}
	return filepath.ToSlash(to), nil
}
