package pipeline

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// blockingReads makes the HTTP client block the one read that reaches the
// offset at of a response, within a packet, until release.
type blockingReads struct {
	http.RoundTripper
	at      int64
	taken   atomic.Bool
	blocked chan struct{}
	release func() // lets the read go on
	open    chan struct{}
	err     error // what the read then returns, or nil for one byte
}

func blockReads(t *testing.T, at int64) *blockingReads {
	t.Helper()
	b := &blockingReads{RoundTripper: httpClient.Transport, at: at, blocked: make(chan struct{}), open: make(chan struct{})}
	b.release = sync.OnceFunc(func() { close(b.open) })
	httpClient.Transport = b
	t.Cleanup(func() { httpClient.Transport = b.RoundTripper })
	return b
}

func (b *blockingReads) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := b.RoundTripper.RoundTrip(r)
	if err == nil {
		var from int64
		fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from)
		resp.Body = &blockingBody{ReadCloser: resp.Body, b: b, pos: from}
	}
	return resp, err
}

type blockingBody struct {
	io.ReadCloser
	b   *blockingReads
	pos int64
}

func (r *blockingBody) Read(p []byte) (int, error) {
	switch {
	case r.pos < r.b.at:
		p = p[:min(int64(len(p)), r.b.at-r.pos)]
	case r.pos == r.b.at && !r.b.taken.Swap(true):
		close(r.b.blocked)
		<-r.b.open
		if r.b.err != nil {
			return 0, r.b.err
		}
		p = p[:1]
	}
	n, err := r.ReadCloser.Read(p)
	r.pos += int64(n)
	return n, err
}

// openBlocked opens av.mkv over HTTP and waits for its demuxer to block in
// a read, past what opening reads.
func openBlocked(t *testing.T) (*Pipeline, *blockingReads, *events) {
	t.Helper()
	root, err := filepath.Abs(testdata())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(root)))
	t.Cleanup(srv.Close)
	b := blockReads(t, 40000)
	ev := &events{}
	// An offset Open itself reads must fail the test, not hang it.
	stuck := time.AfterFunc(10*time.Second, b.release)
	p := open(t, srv.URL+"/av.mkv", ev)
	t.Cleanup(b.release) // before Close, which waits for the read
	if !stuck.Stop() {
		t.Fatal("Open read up to the offset")
	}
	select {
	case <-b.blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("no read reached the offset")
	}
	return p, b, ev
}

func (e *events) errors() (errs []error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ev := range e.list {
		if ev.Kind == EventError {
			errs = append(errs, ev.Err)
		}
	}
	return errs
}

// TestSeekInterruptsARead seeks while the demuxer is within a read: the
// newest seek shows its frame, and playing on reaches the end with no error.
func TestSeekInterruptsARead(t *testing.T) {
	for _, seeks := range [][]time.Duration{
		{time.Second},
		{time.Second, 520 * time.Millisecond},
	} {
		t.Run(fmt.Sprint(seeks), func(t *testing.T) {
			p, b, ev := openBlocked(t)
			for _, s := range seeks {
				p.Seek(s, true)
			}
			b.release()
			run(t, p, 5*time.Second, func(s Status) bool { return s.Frame != nil })
			if got, want := shownPTS(p), seeks[len(seeks)-1]; got < want-20*time.Millisecond || got > want+20*time.Millisecond {
				t.Errorf("shown %v, want the newest seek's %v", got, want)
			}
			p.SetPaused(false)
			run(t, p, 5*time.Second, func(s Status) bool { return s.Ended })
			if errs := ev.errors(); len(errs) != 0 {
				t.Errorf("the seeks gave %v", errs)
			}
		})
	}
}

// TestReadErrorsAreReported fails a read, and interrupts one no seek asked
// for: both must still stop playback with their error.
func TestReadErrorsAreReported(t *testing.T) {
	reported := func(t *testing.T, ev *events) error {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if errs := ev.errors(); len(errs) != 0 {
				return errs[0]
			}
		}
		t.Fatal("no error was reported")
		return nil
	}
	t.Run("read error", func(t *testing.T) {
		_, b, ev := openBlocked(t)
		b.err = errors.New("connection lost")
		b.release()
		if err := reported(t, ev); !strings.Contains(err.Error(), "connection lost") {
			t.Errorf("reported %v", err)
		}
	})
	t.Run("interrupt", func(t *testing.T) {
		p, b, ev := openBlocked(t)
		p.inputs[0].interrupt.Store(true)
		b.release()
		if err := reported(t, ev); !errors.Is(err, ffmpeg.ErrExit) {
			t.Errorf("reported %v", err)
		}
	})
}
