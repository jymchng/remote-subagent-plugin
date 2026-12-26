package rpc

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/meshproto"
)

// The policy arrives with the session, and the daemon hears which directories were made for one.
func TestSpawnWithPolicy(t *testing.T) {
	r := newRig(t, nil)
	var made []string
	r.srv.cfg.Made = func(dir string) { made = append(made, dir) }
	started := &r.starts
	p := &entity.Policy{IdleStop: time.Hour}
	if _, err := r.spawn(meshproto.SpawnRequest{Alias: "one", Prompt: "x", Policy: p}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.spawn(meshproto.SpawnRequest{Alias: "two", Prompt: "x", Cwd: r.root}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(made, []string{filepath.Join(r.work, "one")}) {
		t.Errorf("made %v", made)
	}
	got := *started
	if len(got) != 2 || got[0].Policy != *p || !got[0].OwnDir || got[1].Policy != (entity.Policy{}) || got[1].OwnDir {
		t.Errorf("%+v", got)
	}
}
