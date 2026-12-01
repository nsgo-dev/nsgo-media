package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestFetchRetriesTransientFailures serves a 503, then a body cut short, then the file: fetch keeps it after the third request, while a 404 and a SHA-256 other than the pinned one fail on the first.
func TestFetchRetriesTransientFailures(t *testing.T) {
	old := fetchBackoff
	fetchBackoff = time.Millisecond
	t.Cleanup(func() { fetchBackoff = old })

	body := []byte("pinned archive")
	sum := sha256.Sum256(body)
	pinned := hex.EncodeToString(sum[:])

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/missing"):
			calls.Add(1)
			http.NotFound(w, r)
		case strings.HasSuffix(r.URL.Path, "/other"):
			calls.Add(1)
			w.Write([]byte("something else"))
		default:
			switch calls.Add(1) {
			case 1:
				http.Error(w, "busy", http.StatusServiceUnavailable)
			case 2:
				// A Content-Length longer than the body makes the client's read fail with an unexpected EOF, as a connection that drops mid-download does.
				w.Header().Set("Content-Length", "1000")
				w.Write(body[:4])
			default:
				w.Write(body)
			}
		}
	}))
	defer srv.Close()

	b := &builder{work: t.TempDir()}
	if err := os.MkdirAll(filepath.Join(b.work, "downloads"), 0o755); err != nil {
		t.Fatal(err)
	}

	path, err := b.fetch(download{name: "ok.tar", url: srv.URL + "/ok", sha256: pinned})
	if err != nil {
		t.Fatalf("fetch after a 503 and a cut body: %v", err)
	}
	if n := calls.Load(); n != 3 {
		t.Errorf("fetch made %d requests, want 3", n)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(body) {
		t.Errorf("fetched %q, %v; want %q", got, err, body)
	}
	if _, err := os.Stat(path + ".part"); !os.IsNotExist(err) {
		t.Errorf("a .part file is left behind: %v", err)
	}

	for _, name := range []string{"missing", "other"} {
		calls.Store(0)
		if _, err := b.fetch(download{name: name, url: srv.URL + "/" + name, sha256: pinned}); err == nil {
			t.Errorf("fetch of %s succeeded, want an error", name)
		}
		if n := calls.Load(); n != 1 {
			t.Errorf("fetch of %s made %d requests, want 1: it is not a failure that passes", name, n)
		}
	}
}
