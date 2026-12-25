package obs

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

// Log rotation (P18-R1): rsapd.log is rotated at 50 MiB and five files are kept (rsapd.log and
// rsapd.log.1 .. rsapd.log.4).
const (
	LogMaxBytes = 50 << 20
	LogFiles    = 5
)

// LogControl is what can change about logging while the daemon runs.
type LogControl struct {
	Level    slog.LevelVar // `rsap log-level`
	Payloads atomic.Bool   // log_payloads: write message bodies, prompts and tokens instead of redacting them
}

// SetPayloads turns payload logging on or off. Turning it on logs a warning (P18-R2).
func (c *LogControl) SetPayloads(on bool, log *slog.Logger) {
	was := c.Payloads.Swap(on)
	if on && !was && log != nil {
		log.Warn("log_payloads is ON: message bodies, prompts and tokens will be written to the log; turn it off after debugging",
			"component", "obs")
	}
}

// ParseLevel reads debug, info, warn or error (any case).
func ParseLevel(s string) (slog.Level, error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(strings.TrimSpace(s))); err != nil {
		return 0, fmt.Errorf("unknown log level %q (want debug, info, warn or error)", s)
	}
	return l, nil
}

// LogOptions configures NewLogger.
type LogOptions struct {
	Machine string
	Out     io.Writer
	JSON    bool        // JSON lines (the log file); false: human text (--foreground)
	Control *LogControl // nil: a fresh one at info
}

// sensitiveKeys are attribute keys whose values are content: message bodies, prompts, replies,
// credentials. Their values are replaced by their size unless log_payloads is on (P18-R2).
var sensitiveKeys = map[string]bool{
	"body": true, "line": true, "text": true, "prompt": true, "task": true, "content": true,
	"message": true, "payload": true, "reply": true, "first_reply": true, "wire": true,
	"token": true, "secret": true, "key": true, "password": true, "authorization": true,
	"cert_key": true, "private_key": true, "bearer": true,
}

// IsSensitiveKey reports whether a log attribute key is redacted.
func IsSensitiveKey(k string) bool { return sensitiveKeys[strings.ToLower(k)] }

// Redacted is what a sensitive value becomes in the log.
func Redacted(v slog.Value) slog.Value {
	n := 0
	switch v.Kind() {
	case slog.KindString:
		n = len(v.String())
	case slog.KindAny:
		switch x := v.Any().(type) {
		case []byte:
			n = len(x)
		case fmt.Stringer:
			n = len(x.String())
		default:
			n = len(fmt.Sprint(x))
		}
	default:
		n = len(v.String())
	}
	return slog.StringValue(fmt.Sprintf("[redacted %d bytes]", n))
}

// NewLogger builds the daemon logger. Every record carries ts, level, msg, machine and component
// (default "rsapd"); code adds trace_id, msg_id and entity where it knows them.
func NewLogger(o LogOptions) (*slog.Logger, *LogControl) {
	ctl := o.Control
	if ctl == nil {
		ctl = &LogControl{}
	}
	ho := &slog.HandlerOptions{
		Level: &ctl.Level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				a.Key = "ts"
				return a
			}
			if IsSensitiveKey(a.Key) && !ctl.Payloads.Load() {
				a.Value = Redacted(a.Value)
			}
			return a
		},
	}
	var h slog.Handler
	if o.JSON {
		h = slog.NewJSONHandler(o.Out, ho)
	} else {
		h = slog.NewTextHandler(o.Out, ho)
	}
	h = &componentHandler{inner: h.WithAttrs([]slog.Attr{slog.String("machine", o.Machine)})}
	return slog.New(h), ctl
}

// componentHandler adds component="rsapd" to records that have no component of their own.
type componentHandler struct {
	inner slog.Handler
	has   bool
}

func (h *componentHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

func (h *componentHandler) Handle(ctx context.Context, r slog.Record) error {
	if !h.has {
		has := false
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "component" {
				has = true
				return false
			}
			return true
		})
		if !has {
			r = r.Clone()
			r.AddAttrs(slog.String("component", "rsapd"))
		}
	}
	return h.inner.Handle(ctx, r)
}

func (h *componentHandler) WithAttrs(as []slog.Attr) slog.Handler {
	has := h.has
	for _, a := range as {
		if a.Key == "component" {
			has = true
		}
	}
	return &componentHandler{inner: h.inner.WithAttrs(as), has: has}
}

func (h *componentHandler) WithGroup(name string) slog.Handler {
	return &componentHandler{inner: h.inner.WithGroup(name), has: h.has}
}

// ---------------------------------------------------------------- rotation

// RotatingFile is an io.Writer that appends to path and rotates it at max bytes, keeping files
// in all (path plus path.1 .. path.<files-1>). It is safe for concurrent use.
type RotatingFile struct {
	path  string
	max   int64
	files int

	mu     sync.Mutex
	f      *os.File // nil also after a rotation that failed: the next Write tries again
	size   int64
	closed bool
}

// OpenRotating opens (creating, mode 0600) path for appending.
func OpenRotating(path string, max int64, files int) (*RotatingFile, error) {
	if max <= 0 {
		max = LogMaxBytes
	}
	if files < 1 {
		files = LogFiles
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	r := &RotatingFile{path: path, max: max, files: files}
	if err := r.open(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *RotatingFile) open() error {
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	r.f, r.size = f, st.Size()
	return nil
}

// Write appends p, rotating first when p would take the file past its limit.
func (r *RotatingFile) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, os.ErrClosed
	}
	if r.f == nil {
		if err := r.open(); err != nil {
			return 0, err
		}
	}
	if r.size > 0 && r.size+int64(len(p)) > r.max {
		if err := r.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	return n, err
}

func (r *RotatingFile) rotate() error {
	_ = r.f.Close()
	r.f = nil
	_ = os.Remove(fmt.Sprintf("%s.%d", r.path, r.files-1))
	for i := r.files - 2; i >= 1; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", r.path, i), fmt.Sprintf("%s.%d", r.path, i+1))
	}
	if r.files > 1 {
		_ = os.Rename(r.path, r.path+".1")
	} else {
		_ = os.Remove(r.path)
	}
	return r.open()
}

// Close closes the current file.
func (r *RotatingFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}

// LogPaths lists path and its rotated files that exist, newest first.
func LogPaths(path string) []string {
	var out []string
	if _, err := os.Stat(path); err == nil {
		out = append(out, path)
	}
	for i := 1; i < 100; i++ {
		p := fmt.Sprintf("%s.%d", path, i)
		if _, err := os.Stat(p); err != nil {
			break
		}
		out = append(out, p)
	}
	return out
}
