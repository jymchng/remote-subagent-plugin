package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stubOnlybash is an onlybash program that runs script, a shell case on "$1 $2", in its directory.
func stubOnlybash(t *testing.T, script string) (o *Onlybash, dir string) {
	t.Helper()
	dir = shortDir(t)
	bin := filepath.Join(dir, "onlybash")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncd "+dir+"\ncase \"$1 $2\" in\n"+script+"\nesac\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return New("onlybash", Host{Bin: bin, Dir: dir, Env: os.Environ()}, "").(*Onlybash), dir
}

// A turn that a message started asks for permission in onlybash's approval queue: its task stays RUNNING.
func TestOnlybashQueuedApprovalIsADialog(t *testing.T) {
	pending := "tsk_1"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.String() != "/v1/approvals?state=pending" || r.Header.Get("Authorization") != "Bearer k3y" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		_, _ = fmt.Fprintf(w, `{"approvals":[{"task_id":%q,"action":"bash"}]}`, pending)
	}))
	defer api.Close()
	o, dir := stubOnlybash(t, `"task list") echo '{"tasks":[{"task_id":"tsk_0","session_id":"s","state":"COMPLETED"},{"task_id":"tsk_1","session_id":"s","state":"RUNNING"}]}';;
"status ") cat status;;`)
	if err := errors.Join(os.Mkdir(filepath.Join(dir, "daemon"), 0o700),
		os.WriteFile(filepath.Join(dir, "daemon", "control.key"), []byte("k3y\n"), 0o600),
		os.WriteFile(filepath.Join(dir, "status"), []byte("daemon:  running\nurl:     "+api.URL+"\nlog:     "+dir+"/daemon.log\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = json.NewDecoder(c).Decode(new(map[string]any))
			_ = json.NewEncoder(c).Encode(map[string]any{"ok": true, "state": "busy"})
			_ = c.Close()
		}
	}()
	s := &Session{Agent: "onlybash", ID: "s", Owner: "a", Addr: filepath.Join(dir, "s")}
	dialog := func() string {
		t.Helper()
		st, err := o.Status(context.Background(), s)
		if err != nil || !st.Busy {
			t.Fatalf("%+v %v", st, err)
		}
		return st.Dialog
	}
	if d := dialog(); !strings.Contains(d, "permission request") {
		t.Errorf("a queued approval is not seen: %q", d)
	}
	pending = "tsk_of_another_session"
	if d := dialog(); d != "" {
		t.Errorf("the approval of another session counts: %q", d)
	}
	pending = "tsk_1"
	if err := os.Remove(filepath.Join(dir, "status")); err != nil {
		t.Fatal(err)
	}
	if d := dialog(); d != "" {
		t.Errorf("no daemon to ask: %q", d)
	}
}

func TestOnlybashTrust(t *testing.T) {
	o, dir := stubOnlybash(t, `"trust --hash") if [ "$3" = sha256:ab ]; then echo "$4" > trusted; else echo "onlybash trust: not trusted: the hash of these settings is sha256:ab" >&2; exit 1; fi;;
"--bg --json") [ -f trusted ] || { echo 'onlybash: not started: you have not trusted "/x", and there is no terminal to ask on.' >&2; exit 1; }; echo '{}';;`)
	s := &Session{Agent: "onlybash", Cwd: dir, Name: "x"}
	var e *Error
	if err := o.Start(context.Background(), s, "hi"); !errors.As(err, &e) || e.Code != "not_trusted" || !strings.Contains(e.Msg, " /x:") {
		t.Errorf("a repository its user has not trusted: %v", err)
	}
	o.Trust(context.Background(), "/made/by/rsap")
	if b, _ := os.ReadFile(filepath.Join(dir, "trusted")); strings.TrimSpace(string(b)) != "/made/by/rsap" {
		t.Errorf("trusted %q", b)
	}
	if err := o.Start(context.Background(), s, "hi"); !errors.As(err, &e) || e.Code == "not_trusted" {
		t.Errorf("after the answer: %v", err)
	}
}
