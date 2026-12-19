package config

import (
	"fmt"
	"strconv"
	"strings"
)

// The subset of TOML that config.toml needs, written on the standard library (AGENTS.md: no
// other dependency): comments, [section] headers (one level), key = value with a basic or
// literal string, an integer (underscores allowed), true or false, or a one-line array of
// strings. Everything else is an error naming the line.

type entry struct {
	section, key string
	val          value
	line         int
}

type value struct {
	kind Kind
	text string   // String, Int, Bool
	list []string // List
}

func (v value) as(k Kind) (string, error) {
	if v.kind == k {
		if k == List {
			return strings.Join(v.list, ","), nil
		}
		return v.text, nil
	}
	return "", fmt.Errorf("want a %s, got a %s", k, v.kind)
}

func parse(file, src string) ([]entry, error) {
	var out []entry
	section := ""
	seen := map[string]int{}
	sections := map[string]int{}
	for i, raw := range strings.Split(src, "\n") {
		n := i + 1
		fail := func(f string, a ...any) error { return &Error{File: file, Line: n, Msg: fmt.Sprintf(f, a...)} }
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || line[0] == '#' {
			continue
		}
		if line[0] == '[' {
			rest, _ := cutComment(line)
			rest = strings.TrimSpace(rest)
			if strings.HasPrefix(rest, "[[") {
				return nil, fail("arrays of tables are not supported")
			}
			if !strings.HasSuffix(rest, "]") {
				return nil, fail("section header without a closing ]")
			}
			name := strings.TrimSpace(rest[1 : len(rest)-1])
			if !bareKey(name) {
				return nil, fail("bad section name %q (one level of letters, digits, _ and -)", name)
			}
			if prev, ok := sections[name]; ok {
				return nil, fail("section [%s] repeated (first on line %d)", name, prev)
			}
			sections[name] = n
			section = name
			continue
		}
		k, rest, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fail("want key = value")
		}
		k = strings.TrimSpace(k)
		if !bareKey(k) {
			return nil, fail("bad key %q (letters, digits, _ and -; no dotted or quoted keys)", k)
		}
		if section == "" {
			return nil, fail("key %q outside a [section]", k)
		}
		v, err := parseValue(strings.TrimSpace(rest))
		if err != nil {
			return nil, fail("%s: %v", k, err)
		}
		full := section + "." + k
		if prev, ok := seen[full]; ok {
			return nil, fail("%s set twice (first on line %d)", full, prev)
		}
		seen[full] = n
		out = append(out, entry{section: section, key: k, val: v, line: n})
	}
	return out, nil
}

func bareKey(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// cutComment splits off a trailing # comment that is not inside a string.
func cutComment(s string) (string, string) {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote == '"' && c == '\\':
			i++
		case quote != 0 && c == quote:
			quote = 0
		case quote == 0 && (c == '"' || c == '\''):
			quote = c
		case quote == 0 && c == '#':
			return s[:i], s[i:]
		}
	}
	return s, ""
}

func parseValue(s string) (value, error) {
	s, _ = cutComment(s)
	s = strings.TrimSpace(s)
	if s == "" {
		return value{}, fmt.Errorf("missing value")
	}
	switch {
	case s[0] == '[':
		if !strings.HasSuffix(s, "]") {
			return value{}, fmt.Errorf("array must close on the same line")
		}
		var list []string
		rest := strings.TrimSpace(s[1 : len(s)-1])
		for rest != "" {
			str, tail, err := parseString(rest)
			if err != nil {
				return value{}, fmt.Errorf("array: %v", err)
			}
			list = append(list, str)
			tail = strings.TrimSpace(tail)
			if tail == "" {
				break
			}
			if tail[0] != ',' {
				return value{}, fmt.Errorf("array: want , between strings")
			}
			rest = strings.TrimSpace(tail[1:])
		}
		return value{kind: List, list: list}, nil
	case s[0] == '"' || s[0] == '\'':
		str, tail, err := parseString(s)
		if err != nil {
			return value{}, err
		}
		if strings.TrimSpace(tail) != "" {
			return value{}, fmt.Errorf("unexpected %q after the string", strings.TrimSpace(tail))
		}
		return value{kind: String, text: str}, nil
	case s == "true" || s == "false":
		return value{kind: Bool, text: s}, nil
	}
	digits := strings.TrimPrefix(strings.TrimPrefix(s, "+"), "-")
	if digits != "" && !strings.HasPrefix(digits, "_") && !strings.HasSuffix(digits, "_") && !strings.Contains(digits, "__") {
		if _, err := strconv.ParseInt(strings.ReplaceAll(s, "_", ""), 10, 64); err == nil {
			return value{kind: Int, text: strings.ReplaceAll(s, "_", "")}, nil
		}
	}
	return value{}, fmt.Errorf("unsupported value %q (want a quoted string, an integer, true/false or [\"a\", \"b\"])", s)
}

// parseString reads one basic ("...", with escapes) or literal ('...') string at the start of s.
func parseString(s string) (string, string, error) {
	if s == "" {
		return "", "", fmt.Errorf("want a string")
	}
	switch s[0] {
	case '\'':
		end := strings.IndexByte(s[1:], '\'')
		if end < 0 {
			return "", "", fmt.Errorf("unterminated string")
		}
		return s[1 : 1+end], s[2+end:], nil
	case '"':
		for i := 1; i < len(s); i++ {
			switch s[i] {
			case '\\':
				i++
			case '"':
				str, err := strconv.Unquote(s[:i+1])
				if err != nil {
					return "", "", fmt.Errorf("bad escape in %s", s[:i+1])
				}
				return str, s[i+1:], nil
			}
		}
		return "", "", fmt.Errorf("unterminated string")
	}
	return "", "", fmt.Errorf("want a quoted string, got %q", s)
}
