package spawn

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// FuzzTranscriptTail: the transcript tailer reads a file Claude Code is still writing. Whatever the
// content and wherever a poll lands (mid-line included), reading it in two polls gives the same
// state as reading it in one, and the per-turn slices stay in step with the turn count.
func FuzzTranscriptTail(f *testing.F) {
	if b, err := os.ReadFile("golden/turn-duration.jsonl"); err == nil {
		f.Add(b, 10)
	}
	for _, s := range []string{
		"{\"type\":\"user\",\"message\":{\"content\":\"hi\"}}\n{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":\"yo\"}]}}\n{\"type\":\"system\",\"subtype\":\"turn_duration\"}\n",
		"{\"type\":\"user\"}\n{\"type\":\"assistant\",\"isApiErrorMessage\":true,\"message\":{\"content\":\"bad model\"}}\n",
		"{\"type\":\"system\",\"subtype\":\"turn_duration\"}", "\n\n\r\n", "{\"requestedModel\":\"m\",\"agentSetting\":\"a\",\"isSidechain\":true}\n",
		"not json\n{\"type\":\"assistant\",\"message\":{\"content\":5}}\n",
	} {
		f.Add([]byte(s), 7)
	}
	f.Fuzz(func(t *testing.T, b []byte, cut int) {
		if cut < 0 || cut > len(b) {
			cut = len(b) / 2
		}
		dir := t.TempDir()
		whole, split := filepath.Join(dir, "whole.jsonl"), filepath.Join(dir, "split.jsonl")
		if err := os.WriteFile(whole, b, 0o600); err != nil {
			t.Fatal(err)
		}
		one := (&tailer{path: whole}).poll()

		if err := os.WriteFile(split, b[:cut], 0o600); err != nil {
			t.Fatal(err)
		}
		tl := &tailer{path: split}
		tl.poll()
		fh, err := os.OpenFile(split, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fh.Write(b[cut:]); err != nil {
			t.Fatal(err)
		}
		fh.Close()
		two := tl.poll()
		if !reflect.DeepEqual(one, two) {
			t.Fatalf("one poll %+v, two polls (cut %d) %+v", one, cut, two)
		}
		if one.turns != len(one.replies) || one.turns != len(one.errs) {
			t.Fatalf("turns %d, replies %d, errs %d", one.turns, len(one.replies), len(one.errs))
		}
	})
}
