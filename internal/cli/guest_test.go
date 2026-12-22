package cli

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

// A host with another platform gets that platform's binary of the same release, checked against SHA256SUMS and
// downloaded once (P35-R7).
func TestFetchBinaryForAnotherPlatform(t *testing.T) {
	t.Setenv("RSAP_HOME", t.TempDir())
	t.Setenv("PATH", "/nonexistent") // no cosign
	body := []byte("an arm64 rsap")
	sum := fmt.Sprintf("%x", sha256.Sum256(body))
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		switch r.URL.Path {
		case "/SHA256SUMS":
			fmt.Fprintf(w, "%s  rsap_9.9.9_linux_arm64\n%s  rsap_9.9.9_darwin_arm64\n", sum, strings.Repeat("0", 64))
		case "/rsap_9.9.9_linux_arm64", "/rsap_9.9.9_darwin_arm64":
			w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("RSAP_RELEASE_BASE", srv.URL)
	old := releaseVersion
	releaseVersion = func() string { return "9.9.9" }
	defer func() { releaseVersion = old }()

	p, err := fetchBinary(context.Background(), "linux", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != string(body) {
		t.Fatalf("%s holds %q", p, b)
	}
	n := asked.Load()
	if p2, err := fetchBinary(context.Background(), "linux", "arm64"); err != nil || p2 != p || asked.Load() != n {
		t.Errorf("second time: %s, %v, %d requests more", p2, err, asked.Load()-n)
	}
	if _, err := fetchBinary(context.Background(), "darwin", "arm64"); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Errorf("a binary with a wrong checksum: %v", err)
	}
	if _, err := fetchBinary(context.Background(), "plan9", "amd64"); err == nil {
		t.Error("an unlisted platform was served")
	}

	// a build that is no release has no counterpart to download
	releaseVersion = func() string { return "dev" }
	t.Setenv("RSAP_RELEASE_BASE", "")
	if _, err := fetchBinary(context.Background(), "linux", "arm64"); err == nil || !strings.Contains(err.Error(), "not a release") {
		t.Errorf("dev build: %v", err)
	}
}
