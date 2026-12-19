package discover

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jymchng/remote-subagent-plugin/internal/lazyre"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// maxSessionFile bounds how much of one session file is read. Real files are ~0.6 KB.
const maxSessionFile = 64 << 10

// sessionFileRe is the only file name discovery opens: "<pid>.json". The sibling
// "<pid>.<64 hex>.key" files hold secrets and must never be opened, listed in logs or
// copied; they do not match, so they are skipped on the name alone.
var sessionFileRe = lazyre.New(`^([0-9]{1,10})\.json$`)

// flexString accepts a JSON string or number (procStart is a string in 2.1.336).
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "null" {
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		*f = flexString(v)
		return nil
	}
	*f = flexString(s)
	return nil
}

// sessionFile holds the fields of ~/.claude/sessions/<pid>.json that discovery relies on
// (PRD-10 P10-R1, pinned by golden/session-interactive-2.1.336.json). Unknown fields are
// ignored by encoding/json.
type sessionFile struct {
	PID                 int        `json:"pid"`
	SessionID           string     `json:"sessionId"`
	Cwd                 string     `json:"cwd"`
	StartedAt           int64      `json:"startedAt"`
	ProcStart           flexString `json:"procStart"`
	Kind                string     `json:"kind"`
	MessagingSocketPath string     `json:"messagingSocketPath"`
	Name                string     `json:"name"`
	Status              string     `json:"status"`
	Version             string     `json:"version"`

	short string // first 8 hex of the session id, set by parseSessionFile
}

var (
	errNoSession = errors.New("no sessionId")
	errNoPID     = errors.New("no pid")
)

// parseSessionFile decodes and validates one file. wantPID is the pid in the file name.
func parseSessionFile(b []byte, wantPID int) (sessionFile, error) {
	var s sessionFile
	if err := json.Unmarshal(b, &s); err != nil {
		return s, err
	}
	if s.PID <= 0 {
		return s, errNoPID
	}
	if s.PID != wantPID {
		return s, fmt.Errorf("pid %d in file does not match file name %d", s.PID, wantPID)
	}
	hex := strings.ToLower(strings.ReplaceAll(s.SessionID, "-", ""))
	if hex == "" {
		return s, errNoSession
	}
	if len(hex) < 8 {
		return s, fmt.Errorf("sessionId %q too short", s.SessionID)
	}
	for _, c := range hex[:8] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return s, fmt.Errorf("sessionId %q is not hex", s.SessionID)
		}
	}
	s.SessionID = strings.ToLower(s.SessionID)
	s.short = hex[:8]
	return s, nil
}

// readSessionFile opens <dir>/<name>, which must match sessionFileRe.
func readSessionFile(dir, name string) (sessionFile, error) {
	m := sessionFileRe.FindStringSubmatch(name)
	if m == nil {
		return sessionFile{}, fmt.Errorf("not a session file name")
	}
	pid, _ := strconv.Atoi(m[1])
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return sessionFile{}, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxSessionFile))
	if err != nil {
		return sessionFile{}, err
	}
	return parseSessionFile(b, pid)
}

// sessionFilePID is sessionFileRe without the regexp, for the per-poll hot loop: it accepts
// exactly "<1-10 digits>.json".
func sessionFilePID(name string) (int, bool) {
	const suffix = ".json"
	if len(name) <= len(suffix) || len(name) > 10+len(suffix) || name[len(name)-len(suffix):] != suffix {
		return 0, false
	}
	pid := 0
	for _, c := range []byte(name[:len(name)-len(suffix)]) {
		if c < '0' || c > '9' {
			return 0, false
		}
		pid = pid*10 + int(c-'0')
	}
	return pid, true
}
