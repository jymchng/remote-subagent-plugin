package spawn

import (
	"context"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
	"github.com/jymchng/remote-subagent-plugin/internal/registry"
)

// waker is declared locally and is identical to router.Waker (a sibling package defines
// the real one; this package must not import it).
type waker interface {
	Wake(ctx context.Context, id entity.ID, lines [][]byte) error
}

var _ waker = (*Spawner)(nil)

func newRegistryFor(t interface{ Helper() }) *registry.Registry {
	t.Helper()
	return registry.New("mach1")
}
