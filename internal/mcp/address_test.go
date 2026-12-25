package mcp

import (
	"encoding/json"
	"regexp"
	"testing"
)

// SendMessage of Claude Code refuses an address with an "@" or a "~": no text of a tool may recommend one.
func TestNoTextNamesAnAddressThatSendMessageRefuses(t *testing.T) {
	bad := regexp.MustCompile(`uds:~|@[^\s"]*\.sock`)
	text := instructions
	for _, x := range Tools(Env{All: true}) {
		text += "\n" + x.Description
		b, _ := json.Marshal(x.Schema)
		text += string(b)
	}
	if m := bad.FindString(text); m != "" {
		t.Errorf("%q is in: %s", m, text)
	}
}
