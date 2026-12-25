package peers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// FuzzNames feeds arbitrary strings into every name builder and, when a name is
// produced, creates the symlink for real and checks nothing escaped the directory.
func FuzzNames(f *testing.F) {
	for _, s := range []string{"", "a", "../x", "..", "/etc/passwd", "a/b", "a\x00b", "m1/aaaaaaaa",
		"m1/../../x", "machine:x", "rsap", "all", "@x", ".tmp-1", "a\\b", "ab-cd_ef", "m1-aaaaaaaa", "M1/AAAAAAAA"} {
		f.Add(s, s)
	}
	root, err := os.MkdirTemp("/tmp", "pf")
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { os.RemoveAll(root) })
	dir := filepath.Join(root, "d")
	os.MkdirAll(dir, 0o700)
	p := New(Config{Dir: dir, Machine: "a"}, registry.New("a"), &fakeHandler{})

	f.Fuzz(func(t *testing.T, a, b string) {
		names := []string{entityName(entity.ID(a)), aliasName(a), machineName(a), aliasName(b), machineName(b), entityName(entity.ID(b)), plainAlias(a), plainAlias(b)}
		for _, n := range names {
			if n == "" {
				continue
			}
			if n != filepath.Base(n) || strings.ContainsAny(n, "/\\\x00") || n == "." || n == ".." {
				t.Fatalf("unsafe name %q from %q/%q", n, a, b)
			}
			if !strings.HasSuffix(n, ".sock") || strings.HasPrefix(n, ".tmp-") {
				t.Fatalf("odd name %q", n)
			}
			if filepath.Dir(filepath.Join(dir, n)) != dir {
				t.Fatalf("%q escapes", n)
			}
		}
		if id := entity.ID(a); entityName(id) != "" {
			m, s, ok := id.Split()
			if !ok {
				t.Fatalf("entityName accepted non-splittable ID %q", a)
			}
			if _, err := entity.MakeID(m, s); err != nil {
				t.Fatalf("entityName accepted %q", a)
			}
		}
		if pn := plainAlias(a); pn != "" && (entFileRe.MatchString(pn) || strings.Contains(pn, "@")) {
			t.Fatalf("%q can be the socket of an entity, or is refused by SendMessage", pn)
		}
		if an, tn := aliasName(a), entityName(entity.ID(b)); an != "" && tn != "" {
			if err := p.makeLink(an, tn); err != nil {
				t.Fatalf("makeLink(%q,%q): %v", an, tn, err)
			}
			tgt, err := os.Readlink(filepath.Join(dir, an))
			if err != nil || tgt != tn {
				t.Fatalf("link %q -> %q (%v)", an, tgt, err)
			}
		}
		// Whatever was created, only direct children of dir and root exist.
		if ents, _ := os.ReadDir(root); len(ents) != 1 {
			t.Fatalf("entries outside dir: %v", ents)
		}
	})
}
