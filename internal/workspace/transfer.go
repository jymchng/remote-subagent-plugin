package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
)

// Chunk is how much of a pack one request carries.
const Chunk = 1 << 20

// transferTTL is how long an unfinished transfer may rest, for instance while a link is down.
const transferTTL = time.Hour

// Transfers holds packs that are on their way in or out. A chunk names its offset, so it can be sent again when the
// answer was lost, and a transfer goes on after the link was cut.
type Transfers struct {
	Dir string

	mu sync.Mutex
	m  map[string]*transfer
}

type transfer struct {
	size int64
	sum  string // hex SHA-256
	used time.Time
}

var idRe = lazyre.New(`^[0-9a-f]{32}$`)

// Path is the file of a transfer.
func (t *Transfers) Path(id string) string { return filepath.Join(t.Dir, id) }

// Reset forgets what an earlier run left behind.
func (t *Transfers) Reset() error {
	_ = os.RemoveAll(t.Dir)
	if err := os.MkdirAll(t.Dir, 0o700); err != nil {
		return Errorf(CodeFailed, "%v", err)
	}
	return nil
}

func (t *Transfers) add(id string, x *transfer) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]*transfer{}
	}
	for k, o := range t.m {
		if time.Since(o.used) > transferTTL {
			_ = os.Remove(t.Path(k))
			delete(t.m, k)
		}
	}
	x.used = time.Now()
	t.m[id] = x
}

func (t *Transfers) get(id string) (transfer, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	x := t.m[id]
	if x == nil {
		return transfer{}, Errorf(CodeTransfer, "there is no transfer %q here (any more)", id)
	}
	x.used = time.Now()
	return *x, nil
}

// New reserves a file name for a pack that is made here.
func (t *Transfers) New() (id, file string, err error) {
	if err := os.MkdirAll(t.Dir, 0o700); err != nil {
		return "", "", Errorf(CodeFailed, "%v", err)
	}
	id = Nonce()
	return id, t.Path(id), nil
}

// Offer makes the file of id available to Get.
func (t *Transfers) Offer(id string) (size int64, sum string, err error) {
	size, sum, err = digest(t.Path(id))
	if err == nil {
		t.add(id, &transfer{size: size, sum: sum})
	}
	return size, sum, err
}

func digest(file string) (int64, string, error) {
	f, err := os.Open(file)
	if err != nil {
		return 0, "", Errorf(CodeFailed, "%v", err)
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", Errorf(CodeFailed, "%v", err)
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// Open announces a pack that will arrive with Put. The other side chooses the id, so asking twice does no harm.
func (t *Transfers) Open(id string, size int64, sum string, maxBytes int64) error {
	if !idRe.MatchString(id) || size < 0 || len(sum) != 64 {
		return Errorf(CodeBadRequest, "malformed transfer")
	}
	if size > maxBytes {
		return Errorf(CodeTooLarge, "%s is over workspace.max_bytes of this machine (%s)", Size(size), Size(maxBytes))
	}
	if old, err := t.get(id); err == nil {
		if old.size != size || old.sum != sum {
			return Errorf(CodeBadRequest, "transfer %s exists with other contents", id)
		}
		return nil
	}
	if err := os.MkdirAll(t.Dir, 0o700); err != nil {
		return Errorf(CodeFailed, "%v", err)
	}
	f, err := os.OpenFile(t.Path(id), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return Errorf(CodeFailed, "%v", err)
	}
	if err := f.Close(); err != nil {
		return Errorf(CodeFailed, "%v", err)
	}
	t.add(id, &transfer{size: size, sum: sum})
	return nil
}

// Put stores one chunk.
func (t *Transfers) Put(id string, off int64, data []byte) error {
	x, err := t.get(id)
	if err != nil {
		return err
	}
	if off < 0 || len(data) > Chunk || off+int64(len(data)) > x.size {
		return Errorf(CodeBadRequest, "a chunk outside the transfer")
	}
	f, err := os.OpenFile(t.Path(id), os.O_WRONLY, 0)
	if err != nil {
		return Errorf(CodeFailed, "%v", err)
	}
	_, err = f.WriteAt(data, off)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Errorf(CodeFailed, "%v", err)
	}
	return nil
}

// Get reads one chunk.
func (t *Transfers) Get(id string, off int64) ([]byte, error) {
	x, err := t.get(id)
	if err != nil {
		return nil, err
	}
	if off < 0 || off > x.size {
		return nil, Errorf(CodeBadRequest, "a chunk outside the transfer")
	}
	f, err := os.Open(t.Path(id))
	if err != nil {
		return nil, Errorf(CodeFailed, "%v", err)
	}
	defer f.Close()
	b := make([]byte, min(Chunk, x.size-off))
	if _, err := io.ReadFull(io.NewSectionReader(f, off, int64(len(b))), b); err != nil {
		return nil, Errorf(CodeFailed, "%v", err)
	}
	return b, nil
}

// Complete returns the file of a transfer once all of it has arrived intact.
func (t *Transfers) Complete(id string) (string, error) {
	x, err := t.get(id)
	if err != nil {
		return "", err
	}
	size, sum, err := digest(t.Path(id))
	if err != nil {
		return "", err
	}
	if size != x.size || sum != x.sum {
		return "", Errorf(CodeTransfer, "the transfer is incomplete or damaged")
	}
	return t.Path(id), nil
}

// Drop deletes a transfer.
func (t *Transfers) Drop(id string) {
	if !idRe.MatchString(id) {
		return
	}
	t.mu.Lock()
	delete(t.m, id)
	t.mu.Unlock()
	_ = os.Remove(t.Path(id))
}
