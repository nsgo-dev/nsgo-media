package pipeline

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// request names a request by its path and byte range.
func request(r *http.Request) string {
	return strings.TrimSpace(r.URL.Path + " " + r.Header.Get("Range"))
}

// viaTransport marks and records the requests it carries, and leaves the
// response's Request unset, as a RoundTripper may.
type viaTransport struct {
	name string
	mu   sync.Mutex
	seen []string
}

func (v *viaTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	v.mu.Lock()
	v.seen = append(v.seen, request(r))
	v.mu.Unlock()
	r = r.Clone(r.Context())
	r.Header.Set("X-Via", v.name)
	resp, err := http.DefaultTransport.RoundTrip(r)
	if resp != nil {
		resp.Request = nil
	}
	return resp, err
}

func (v *viaTransport) requests() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.seen)
}

// viaServer serves testdata, recording the requests of each client.
func viaServer(t *testing.T, extra map[string]http.HandlerFunc) (*httptest.Server, func() map[string][]string) {
	t.Helper()
	root, err := filepath.Abs(testdata())
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.Dir(root)))
	for path, h := range extra {
		mux.HandleFunc(path, h)
	}
	var mu sync.Mutex
	got := map[string][]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got[r.Header.Get("X-Via")] = append(got[r.Header.Get("X-Via")], request(r))
		mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, func() map[string][]string {
		mu.Lock()
		defer mu.Unlock()
		out := map[string][]string{}
		for k, v := range got {
			out[k] = slices.Clone(v)
		}
		return out
	}
}

func TestClientCarriesEveryRequest(t *testing.T) {
	// A playlist whose subtitles are a rendition of their own.
	subs := map[string]http.HandlerFunc{
		"/subs/master.m3u8": func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "#EXTM3U\n#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"s\",NAME=\"en\",DEFAULT=YES,AUTOSELECT=YES,URI=\"s.m3u8\"\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=112800,SUBTITLES=\"s\"\n/hls/v1.m3u8\n")
		},
		"/subs/s.m3u8": func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\ns.vtt\n#EXT-X-ENDLIST\n")
		},
		"/subs/s.vtt": func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "WEBVTT\n\n00:00.000 --> 00:05.000\nHello\n")
		},
		// The segments resolve against where the manifest was found.
		"/moved.m3u8": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/hls-aes/index.m3u8", http.StatusFound)
		},
	}
	for _, c := range []struct {
		name, src, audio string
		seek             time.Duration
		want             []string
	}{
		{"file", "/av.mkv", "", time.Second, []string{"/av.mkv"}},
		{"external audio", "/dash-video.mp4", "/dash-audio.m4a", time.Second, []string{"/dash-video.mp4", "/dash-audio.m4a"}},
		{"hls", "/hls/master.m3u8", "", 4 * time.Second, []string{"/hls/master.m3u8", "/hls/v0.m3u8", "/hls/v1.m3u8", "/hls/v0_0.ts", "/hls/v1_0.ts"}},
		{"hls aes", "/moved.m3u8", "", time.Second, []string{"/moved.m3u8", "/hls-aes/index.m3u8", "/hls-aes/key.bin", "/hls-aes/s0.ts", "/hls-aes/s1.ts", "/hls-aes/s2.ts"}},
		{"hls subtitles", "/subs/master.m3u8", "", 4 * time.Second, []string{"/subs/master.m3u8", "/hls/v1_5.ts"}},
		{"dash", "/dash/manifest.mpd", "", 3 * time.Second, []string{"/dash/manifest.mpd", "/dash/init-0.m4s", "/dash/chunk-2-007.m4s"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "dash" && !ffmpeg.HasDemuxer("dash") {
				t.Skip("the FFmpeg loaded has no DASH demuxer")
			}
			srv, got := viaServer(t, subs)
			via := &viaTransport{name: "app"}
			client := &http.Client{Transport: via}
			var ev events
			p := New(Options{OpenOutput: silent, OnEvent: ev.add})
			t.Cleanup(p.Close)
			var audio *Source
			if c.audio != "" {
				audio = &Source{Location: srv.URL + c.audio, Client: client}
			}
			if _, err := p.OpenSources(Source{Location: srv.URL + c.src, Client: client}, audio); err != nil {
				t.Fatal(err)
			}
			p.Seek(c.seek, true)
			p.SetPaused(false)
			run(t, p, 15*time.Second, func(st Status) bool { return st.Ended })
			p.Close()
			if ev.has(EventError) {
				t.Errorf("events %+v", ev.list)
			}
			sent := sentAll(t, via, got())
			for _, w := range c.want {
				if !slices.ContainsFunc(sent, func(r string) bool { return r == w || strings.HasPrefix(r, w+" ") }) {
					t.Errorf("%s was not read: %v", w, sent)
				}
			}
		})
	}
}

// sentAll checks that what a server got is what via sent, and gives it.
func sentAll(t *testing.T, via *viaTransport, got map[string][]string) []string {
	t.Helper()
	sent, app := via.requests(), got[via.name]
	slices.Sort(sent)
	slices.Sort(app)
	if len(got) != 1 || !slices.Equal(app, sent) {
		t.Errorf("the server got %v, the client sent %v", got, sent)
	}
	return sent
}

// TestClientCarriesSingleFiles plays DASH whose representations are single
// files: the probes for their indexes, the segments those list and, without
// an index, the file downloaded anew by a seek back.
func TestClientCarriesSingleFiles(t *testing.T) {
	if !ffmpeg.HasDemuxer("dash") {
		t.Skip("the FFmpeg loaded has no DASH demuxer")
	}
	const probe = "bytes=0-65535"
	for _, l := range []dashLayout{{name: "index", index: true}, {name: "no index"}} {
		t.Run(l.name, func(t *testing.T) {
			srv, got := viaServer(t, singleFiles(t, l, 3<<20)) // more than is read ahead
			via := &viaTransport{name: "app"}
			var ev events
			p := New(Options{OpenOutput: silent, OnEvent: ev.add})
			t.Cleanup(p.Close)
			if _, err := p.OpenSources(Source{Location: srv.URL + "/one/manifest.mpd", Client: &http.Client{Transport: via}}, nil); err != nil {
				t.Fatal(err)
			}
			// Seek back once the queues are full, which interrupts no read.
			p.Seek(2020*time.Millisecond, true)
			landsAt(t, p, 2020*time.Millisecond)
			buffered, since := p.Buffered(), time.Now()
			run(t, p, 5*time.Second, func(Status) bool {
				if b := p.Buffered(); b != buffered {
					buffered, since = b, time.Now()
				}
				return time.Since(since) > 200*time.Millisecond
			})
			opened := len(via.requests())
			p.Seek(1020*time.Millisecond, true)
			landsAt(t, p, 1020*time.Millisecond)
			back := via.requests()[opened:]
			// And back from the end, where the demuxer starts over, to play
			// what is left: paused, it reads no further than the queues need.
			p.Seek(5020*time.Millisecond, true)
			landsAt(t, p, 5020*time.Millisecond)
			endRead(t, p)
			p.Seek(3420*time.Millisecond, true)
			landsAt(t, p, 3420*time.Millisecond)
			playsOut(t, p, &ev, 3420*time.Millisecond)
			p.Close()
			sent := sentAll(t, via, got())
			for rep := range 3 {
				if r := fmt.Sprintf("/one/%d.mp4 %s", rep, probe); !slices.Contains(sent, r) {
					t.Errorf("no probe %q in %v", r, sent)
				}
			}
			// With an index the seek back asks for whole ranges, without one
			// for the rest of the file from within it.
			anew := slices.ContainsFunc(back, func(r string) bool {
				_, rng, _ := strings.Cut(r, " bytes=")
				from, end, _ := strings.Cut(rng, "-")
				return from != "" && from != "0" && (end != "") == l.index
			})
			if !anew {
				t.Errorf("the seek back sent %v", back)
			}
		})
	}
}

func TestDefaultClient(t *testing.T) {
	if clientFor(nil) != httpClient {
		t.Error("a source without a client has another than the default")
	}
	tr := httpClient.Transport.(*http.Transport)
	if httpClient.Timeout != 0 || tr.Proxy == nil || tr.ResponseHeaderTimeout != 15*time.Second {
		t.Errorf("default client %+v", httpClient)
	}
	srv, got := viaServer(t, nil)
	open(t, srv.URL+"/hls-aes/index.m3u8", nil).Close()
	if by := got(); len(by) != 1 || len(by[""]) == 0 {
		t.Errorf("the server got %v", by)
	}
}

func TestClientTimeoutLeavesTheBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := range 4 {
			fmt.Fprint(w, i)
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
		}
	}))
	defer srv.Close()
	app := &http.Client{Timeout: 150 * time.Millisecond}
	client := clientFor(app)
	h, err := newHTTPSource(t.Context(), client, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if b, err := io.ReadAll(h); err != nil || string(b) != "0123" {
		t.Errorf("a file read %q, %v", b, err)
	}
	seg, err := newSegmentSource(t.Context(), client, srv.URL, nil, 0, 0, new(bandwidth))
	if err != nil {
		t.Fatal(err)
	}
	defer seg.Close()
	if b, err := io.ReadAll(seg); err != nil || string(b) != "0123" {
		t.Errorf("a segment read %q, %v", b, err)
	}
	if app.Timeout != 150*time.Millisecond || app.Transport != nil {
		t.Errorf("the app's client changed: %+v", app)
	}
}

// TestClientKeepsFFmpegOut has a manifest FFmpeg's demuxer reads by itself,
// as external audio, name a segment by a protocol it has: file stands in
// for the network ones, which the libraries built here lack.
func TestClientKeepsFFmpegOut(t *testing.T) {
	seg := filepath.ToSlash(fixture(t, "hls/v1_0.ts"))
	if _, err := os.Stat(seg); err != nil {
		t.Fatal(err)
	}
	srv, _ := viaServer(t, map[string]http.HandlerFunc{
		"/own.m3u8": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nfile:%s\n#EXT-X-ENDLIST\n", seg)
		},
	})
	for _, client := range []*http.Client{nil, {Transport: &viaTransport{name: "app"}}} {
		p := New(Options{OpenOutput: silent})
		_, err := p.OpenSources(Source{Location: srv.URL + "/dash-video.mp4", Client: client},
			&Source{Location: srv.URL + "/own.m3u8", Client: client})
		p.Close()
		if (err == nil) != (client == nil) {
			t.Errorf("with client %v: %v", client != nil, err)
		}
	}
}

func TestSubtitlesAreNoRequest(t *testing.T) {
	srv, got := viaServer(t, nil)
	p := open(t, fixture(t, "av.mkv"), nil)
	for _, name := range []string{"/sub.srt", "/vobsub.idx"} {
		if _, err := p.AddSubtitles(srv.URL + name); err == nil {
			t.Errorf("%s was added from a URL", name)
		}
	}
	if by := got(); len(by) != 0 {
		t.Errorf("the server got %v", by)
	}
}
