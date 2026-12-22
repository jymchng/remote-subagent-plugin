package guest

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/pki"
	"github.com/jymchng/remote-subagent-plugin/internal/sshhost"
)

// ask sends one request the way a sponsor does. The daemon cannot start (its binary is /bin/false), so an accepted
// request ends in guest_bootstrap_failed or a plain error, and a refused one before that.
func ask(t *testing.T, home string, q Request) Reply {
	t.Helper()
	b, _ := json.Marshal(q)
	var out bytes.Buffer
	if err := Serve(home, "/bin/false", bytes.NewReader(append(b, '\n')), &out, nil); err != nil {
		t.Fatal(err)
	}
	var r Reply
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &r); err != nil {
		t.Fatalf("%q: %v", out.String(), err)
	}
	return r
}

func TestOneSponsorAtATime(t *testing.T) {
	m, err := pki.Init(t.TempDir(), "alpha", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(t.TempDir(), sshhost.MeshShort(m.Self.MeshID))
	q := Request{Op: "start", CA: string(m.Self.CACert()), Settings: `{"env":{}}`,
		State: State{MeshID: m.Self.MeshID, Machine: "box", Sponsor: "alpha"}}

	other := q
	other.Elsewhere = "beta"
	if r := ask(t, home, other); r.Code != sshhost.CodeBusy || !strings.Contains(r.Error, "beta") {
		t.Fatalf("beta has a guest of that name on another host: %+v", r)
	}
	if _, err := Load(home); err == nil {
		t.Fatal("the refused request made a guest")
	}
	if r := ask(t, home, q); r.Code == sshhost.CodeBusy || r.Error == "" {
		t.Fatalf("first sponsor: %+v", r)
	}
	if st, err := os.Stat(filepath.Join(home, "claude-settings.json")); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("the forwarded settings: %v %v", st, err)
	}

	second := q
	second.State.Sponsor, second.Settings = "beta", ""
	if r := ask(t, home, second); r.Code != sshhost.CodeBusy || !strings.Contains(r.Error, "works for alpha") {
		t.Fatalf("second sponsor: %+v", r)
	}
	renamed := q
	renamed.State.Machine = "box2"
	if r := ask(t, home, renamed); r.Code != sshhost.CodeBusy || !strings.Contains(r.Error, "called box") {
		t.Fatalf("another name: %+v", r)
	}
	second.Takeover, second.Elsewhere = true, "alpha"
	if r := ask(t, home, second); r.Code == sshhost.CodeBusy {
		t.Fatalf("takeover: %+v", r)
	}
	if st, err := Load(home); err != nil || st.Sponsor != "beta" {
		t.Errorf("after the takeover: %+v %v", st, err)
	}
	if _, err := os.Stat(filepath.Join(home, "claude-settings.json")); err == nil {
		t.Error("the old sponsor's settings, which can hold its token, are still there")
	}

	promote := Request{Op: "promote", State: q.State}
	if r := ask(t, home, promote); r.Code != sshhost.CodeBusy {
		t.Errorf("a former sponsor may promote: %+v", r)
	}
	wrong := q
	wrong.State.MeshID = "another"
	if r := ask(t, home, wrong); r.Error == "" {
		t.Error("a request for another mesh was accepted")
	}
}
