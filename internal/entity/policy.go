package entity

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Policy is what ends a session without anybody asking (PRD-26). It is not a field of Entity: only the machine that has
// the session needs it, and older versions reject a registry frame with fields they do not know.
//
// In a request, 0 means "not given" (the machine's default applies) and a negative value "none, whatever the default".
type Policy struct {
	Timeout  time.Duration `json:"timeout,omitempty"`   // since it was started
	IdleStop time.Duration `json:"idle_stop,omitempty"` // since its last turn ended
	MaxTurns int           `json:"max_turns,omitempty"`
}

// None is a Policy value that was set to nothing.
const None = -1

// ParseSpan reads a length of time: 90s, 30m, 1h30m, and also 7d and 2w. "0" is 0.
func ParseSpan(s string) (time.Duration, error) {
	bad := fmt.Errorf("%q is not a length of time such as 90s, 30m, 2h or 7d", s)
	s = strings.TrimSpace(s)
	if s == "0" {
		return 0, nil
	}
	var total time.Duration
	for _, u := range []struct {
		suffix string
		unit   time.Duration
	}{{"w", 7 * 24 * time.Hour}, {"d", 24 * time.Hour}} {
		if n, rest, ok := strings.Cut(s, u.suffix); ok {
			v, err := strconv.ParseUint(n, 10, 16) // 65535 weeks fit in a Duration nearly four times over
			if err != nil {
				return 0, bad
			}
			total, s = total+time.Duration(v)*u.unit, rest
			if s == "" {
				return total, nil
			}
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 || d+total < d {
		return 0, bad
	}
	return total + d, nil
}

// Span prints a length of time without the zeros of Duration.String: 2h, 1h30m, 7d.
func Span(d time.Duration) string {
	if d < time.Second {
		return d.String()
	}
	d = d.Round(time.Second)
	out := ""
	for _, u := range []struct {
		suffix string
		unit   time.Duration
	}{{"d", 24 * time.Hour}, {"h", time.Hour}, {"m", time.Minute}, {"s", time.Second}} {
		if n := d / u.unit; n > 0 {
			out += fmt.Sprintf("%d%s", n, u.suffix)
			d -= n * u.unit
		}
	}
	return out
}

// SetSpan reads the value of --timeout or --idle-stop into p: "0" is none.
func SetSpan(p *time.Duration, s string) error {
	d, err := ParseSpan(s)
	if err != nil {
		return err
	}
	if d > 0 && d < time.Second {
		return fmt.Errorf("%s is too short: use at least 1s, or 0 for none", s)
	}
	if *p = d; d == 0 {
		*p = None
	}
	return nil
}

// SetTurns reads the value of --max-turns: "0" is none.
func SetTurns(p *int, s string) error {
	n, err := strconv.ParseUint(strings.TrimSpace(s), 10, 31)
	if err != nil {
		return fmt.Errorf("%q is not a number of turns", s)
	}
	if *p = int(n); n == 0 {
		*p = None
	}
	return nil
}
