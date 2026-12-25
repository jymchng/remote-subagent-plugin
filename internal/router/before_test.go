package router

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"testing"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

// Before sees every write, and its error decides what becomes of the line.
func TestBefore(t *testing.T) {
	var asked []entity.ID
	var err error
	wrote := 0
	r := &Router{ctx: context.Background(), cfg: Config{
		Before: func(id entity.ID) error { asked = append(asked, id); return err },
		Other:  func(context.Context, entity.ID, []byte) error { wrote++; return nil },
	}}
	other, e := entity.Entity{ID: "m/1", SessionID: "codex:x"}, entity.Entity{ID: "m/2", Socket: t.TempDir() + "/none"}
	if got := r.write(other, []byte("x")); got != nil || wrote != 1 || len(asked) != 1 || asked[0] != other.ID {
		t.Fatal(got, wrote, asked) // a session of another coding agent is asked about too
	}
	asked = nil
	if got := r.write(e, []byte("x")); !isGone(got) || len(asked) != 1 || asked[0] != e.ID {
		t.Fatal(got, asked)
	}
	err = errors.New("no more")
	if got := r.write(e, []byte("x")); got != err || isGone(got) {
		t.Fatal(got)
	}
	err = fmt.Errorf("stopping: %w", syscall.ECONNREFUSED)
	if got := r.write(e, []byte("x")); !isGone(got) {
		t.Fatal(got)
	}
	if got := r.write(other, []byte("x")); got == nil || wrote != 1 {
		t.Fatal("written all the same", got)
	}
}
