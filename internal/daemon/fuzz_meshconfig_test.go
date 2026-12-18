package daemon

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// FuzzLoadMeshConfig: the mesh.json parser (P20-R4, config parser) never panics, and whatever it
// accepts survives SaveMeshConfig and a second load unchanged.
func FuzzLoadMeshConfig(f *testing.F) {
	for _, s := range []string{
		`{}`, `{"listen":"0.0.0.0:7443","peers":[{"machine":"m2","addr":"10.0.0.2:7443"}]}`,
		`{"listen":":7443","peers":[]}`, `{"peers":null}`, `{"peers":[{}]}`, `null`, ``, `[]`, `{"listen":1}`,
		`{"listen":"\u0000\ud800","peers":[{"machine":"\"","addr":"\\"}]}`, `{"listen":"a","listen":"b"}`,
		`{"peers":[{"machine":"m","addr":"x","extra":true}]}`, "{\"listen\":\"\xff\"}",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		dir := t.TempDir()
		p := filepath.Join(dir, "mesh.json")
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := LoadMeshConfig(p)
		if err != nil {
			return
		}
		q := filepath.Join(dir, "again.json")
		if err := SaveMeshConfig(q, c); err != nil {
			t.Fatalf("save of a loaded config: %v", err)
		}
		c2, err := LoadMeshConfig(q)
		if err != nil {
			t.Fatalf("a saved config does not load: %v", err)
		}
		if len(c.Peers) == 0 && len(c2.Peers) == 0 {
			c.Peers, c2.Peers = nil, nil
		}
		if !reflect.DeepEqual(c, c2) {
			t.Fatalf("round trip changed the config: %+v -> %+v", c, c2)
		}
	})
}
