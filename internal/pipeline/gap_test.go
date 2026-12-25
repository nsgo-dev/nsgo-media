package pipeline

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/audioout"
)

// The audio tracks of gaps.mkv, whose picture runs for 8 s: sound until
// 1 s, from 3 s on, and until 1 s and from 4 to 5 s, twice.
const (
	gapsShort = 1 + iota
	gapsLate
	gapsGap
	gapsAC3
)

const gapsLast = 7980 * time.Millisecond // the last frame, from the start

// sound counts the device frames that carried sound.
type sound struct{ frames atomic.Int64 }

func (s *sound) open(fill audioout.Fill) (audioout.Output, error) {
	return audioout.NewNull(48000, 2, func(dst []float32) {
		fill(dst)
		for _, v := range dst {
			if v != 0 {
				s.frames.Add(int64(len(dst) / 2))
				return
			}
		}
	}), nil
}

// openGaps opens src, gaps.mkv, playing its audio track.
func openGaps(t *testing.T, src string, track int, opts Options) (*Pipeline, *events, *sound) {
	t.Helper()
	ev, heard := &events{}, &sound{}
	opts.OnEvent, opts.OpenOutput = ev.add, heard.open
	p := New(opts)
	t.Cleanup(p.Close)
	if _, err := p.Open(src); err != nil {
		t.Fatal(err)
	}
	if err := p.SelectAudio(track); err != nil {
		t.Fatal(err)
	}
	return p, ev, heard
}

func (e *events) count(k EventKind) (n int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ev := range e.list {
		if ev.Kind == k {
			n++
		}
	}
	return n
}

// keepsTime plays until cond holds, failing where the position leaves the
// time that passed at the rate. It returns the frames shown.
func keepsTime(t *testing.T, p *Pipeline, timeout time.Duration, cond func(Status) bool) (shown int) {
	t.Helper()
	var began time.Time
	var from time.Duration
	run(t, p, timeout, func(s Status) bool {
		if s.Frame != nil {
			shown++
		}
		if p.waitFirst || s.Ended {
			return cond(s)
		}
		if began.IsZero() {
			began, from = time.Now(), s.Position
		}
		want := from + time.Duration(float64(time.Since(began))*p.Rate())
		if d := s.Position - want; absDur(d) > 300*time.Millisecond {
			t.Fatalf("at %v where %v should play", s.Position, want)
		}
		return cond(s)
	})
	return shown
}

// endsOnce checks the end p just reached, at the frame last: it comes
// once, and the position stays.
func endsOnce(t *testing.T, p *Pipeline, ev *events, last time.Duration) {
	t.Helper()
	at := p.Position()
	if s := shownPTS(p); absDur(s-last) > 30*time.Millisecond {
		t.Errorf("ended showing %v, want the last frame, at %v", s, last)
	}
	for range 40 {
		p.Tick()
		time.Sleep(8 * time.Millisecond)
	}
	if n := ev.count(EventEnded); n != 1 {
		t.Errorf("the end reported %d times", n)
	}
	if now := p.Position(); now != at {
		t.Errorf("the position went from %v to %v after the end", at, now)
	}
	if errs := ev.errors(); len(errs) > 0 {
		t.Errorf("errors %v", errs)
	}
}

func ended(s Status) bool { return s.Ended }

// TestPlaysWithoutSound plays a picture longer than its sound, sound that
// starts late and sound with a gap: time goes on where there is none, and
// the sound there is all plays.
func TestPlaysWithoutSound(t *testing.T) {
	for _, c := range []struct {
		name  string
		track int
		rate  float64
		sound time.Duration
	}{
		{"short", gapsShort, 1, time.Second},
		{"late", gapsLate, 1, 5 * time.Second},
		{"gap", gapsGap, 1, 2 * time.Second},
		{"short at 2x", gapsShort, 2, time.Second / 2},
		{"late at 2x", gapsLate, 2, 5 * time.Second / 2},
		{"gap at 2x", gapsGap, 2, time.Second},
		{"gap at 0.75x", gapsGap, 0.75, 2 * time.Second * 4 / 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p, ev, heard := openGaps(t, fixture(t, "gaps.mkv"), c.track, Options{Software: true})
			p.SetRate(c.rate)
			p.SetPaused(false)
			shown := keepsTime(t, p, 14*time.Second, ended)
			endsOnce(t, p, ev, gapsLast)
			if shown < 150 {
				t.Errorf("%d frames shown of 200", shown)
			}
			if got := time.Duration(heard.frames.Load()) * time.Second / 48000; absDur(got-c.sound) > 150*time.Millisecond {
				t.Errorf("%v of sound played, want %v", got, c.sound)
			}
		})
	}
}

// TestSoundKeepsItsPlace starts sound where the picture is at its time:
// after a late start and a gap, and at a rate.
func TestSoundKeepsItsPlace(t *testing.T) {
	for _, c := range []struct {
		name  string
		track int
		rate  float64
		from  time.Duration
		at    time.Duration
	}{
		{"late", gapsLate, 1, 2 * time.Second, 3 * time.Second},
		{"gap", gapsGap, 1, 3 * time.Second, 4 * time.Second},
		{"gap at 2x", gapsGap, 2, 3 * time.Second, 4 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p, _, heard := openGaps(t, fixture(t, "gaps.mkv"), c.track, Options{Software: true})
			p.SetRate(c.rate)
			p.Seek(c.from, true)
			p.SetPaused(false)
			keepsTime(t, p, 5*time.Second, func(Status) bool { return heard.frames.Load() > 0 })
			if d := p.Position() - c.at; absDur(d) > 30*time.Millisecond {
				t.Errorf("sound from %v started at %v", c.at, p.Position())
			}
		})
	}
}

// TestSilenceSeeksAndPauses seeks into the part without sound and back,
// and pauses and steps there.
func TestSilenceSeeksAndPauses(t *testing.T) {
	t.Parallel()
	p, ev, heard := openGaps(t, fixture(t, "gaps.mkv"), gapsShort, Options{Software: true})
	at := func(d time.Duration) func(Status) bool {
		return func(s Status) bool { return !p.waitFirst && s.Position >= d }
	}
	p.SetPaused(false)
	p.Seek(5*time.Second, true)
	keepsTime(t, p, 5*time.Second, at(5500*time.Millisecond))
	if n := heard.frames.Load(); n > 0 {
		t.Errorf("%d frames of sound where there is none", n)
	}

	p.SetPaused(true)
	stopped := p.Tick().Position
	for range 25 {
		p.Tick()
		time.Sleep(8 * time.Millisecond)
	}
	if got := p.Position(); got != stopped {
		t.Errorf("paused at %v, then at %v", stopped, got)
	}
	was := shownPTS(p)
	p.Step(1)
	run(t, p, 2*time.Second, func(Status) bool { return shownPTS(p) > was })
	if d := shownPTS(p) - was; d > 50*time.Millisecond {
		t.Errorf("a step moved %v", d)
	}
	p.SetPaused(false)
	keepsTime(t, p, 5*time.Second, at(6*time.Second))

	// Back into the sound, and out of it at another rate.
	p.Seek(0, true)
	keepsTime(t, p, 5*time.Second, at(800*time.Millisecond))
	if n := heard.frames.Load(); n < 48000/2 {
		t.Errorf("%d frames of sound after seeking back", n)
	}
	// The queue holds the rest of the sound, which drains as this seeks.
	p.Seek(500*time.Millisecond, true)
	keepsTime(t, p, 5*time.Second, at(1500*time.Millisecond))
	p.SetRate(2)
	keepsTime(t, p, 5*time.Second, at(5*time.Second))
	p.SetRate(1)
	p.Seek(7*time.Second, false)
	keepsTime(t, p, 5*time.Second, ended)
	endsOnce(t, p, ev, gapsLast)

	// From the end, playing starts over with its sound.
	before := heard.frames.Load()
	p.SetPaused(true)
	p.SetPaused(false)
	keepsTime(t, p, 5*time.Second, at(1200*time.Millisecond))
	if n := heard.frames.Load() - before; n < 48000/2 {
		t.Errorf("%d frames of sound after starting over", n)
	}
}

// TestLoopsFromThePicturesEnd loops a picture longer than its sound.
func TestLoopsFromThePicturesEnd(t *testing.T) {
	t.Parallel()
	p, ev, heard := openGaps(t, fixture(t, "gaps.mkv"), gapsShort, Options{Software: true})
	p.SetLoop(true)
	p.SetPaused(false)
	p.Seek(7*time.Second, true)
	keepsTime(t, p, 5*time.Second, func(Status) bool { return shownPTS(p) >= gapsLast-50*time.Millisecond })
	run(t, p, time.Second, func(s Status) bool { return !p.waitFirst && s.Position < time.Second })
	keepsTime(t, p, 5*time.Second, func(s Status) bool { return !p.waitFirst && s.Position > time.Second && s.Position < 2*time.Second })
	if ev.has(EventEnded) {
		t.Error("a loop reported the end")
	}
	if heard.frames.Load() == 0 {
		t.Error("the loop played no sound")
	}
}

// TestPassthroughSilence plays AC-3 with a gap, passed through: pause
// bursts fill it.
func TestPassthroughSilence(t *testing.T) {
	t.Parallel()
	e := &endpoint{}
	p, ev, _ := openGaps(t, fixture(t, "gaps.mkv"), gapsAC3, Options{Software: true, Passthrough: PassAC3, OpenPassthrough: e.openIEC})
	p.SetPaused(false)
	keepsTime(t, p, 12*time.Second, ended)
	endsOnce(t, p, ev, gapsLast)
	if o := p.AudioOutput(); !o.Passthrough {
		t.Fatalf("played as %+v", o)
	}
	s, _ := e.sent(0)
	// 62 packets of 1536 samples, each a burst, and seeking to the picture's
	// first frame skips the first.
	if data, pauses := bursts(t, s, 1, 1536*4, 0); data < 61 || pauses < 48000*5/4 {
		t.Errorf("%d bursts and %d pauses sent", data, pauses)
	}
}

// TestPicturePlaysOnUnread plays past the sound of a file whose rest is
// still to be read, so nothing says yet that the sound is over.
func TestPicturePlaysOnUnread(t *testing.T) {
	root, err := filepath.Abs(testdata())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(root)))
	t.Cleanup(srv.Close)
	b := blockReads(t, 68000) // before the picture of 7 s
	p, ev, _ := openGaps(t, srv.URL+"/gaps.mkv", gapsShort, Options{Software: true})
	t.Cleanup(b.release)
	p.SetRate(2)
	p.SetPaused(false)
	keepsTime(t, p, 10*time.Second, func(s Status) bool { return s.Position > 6*time.Second })
	if ev.has(EventBuffering) {
		t.Error("buffered with the picture read")
	}
	b.release()
	keepsTime(t, p, 5*time.Second, ended)
	endsOnce(t, p, ev, gapsLast)
}

// join is the parts of dash/ as one fragmented file: a track's
// initialization segment and segments.
func join(t *testing.T, names ...string) http.HandlerFunc {
	t.Helper()
	var data []byte
	for _, n := range names {
		b, err := os.ReadFile(fixture(t, "dash/"+n+".m4s"))
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, b...)
	}
	return func(w http.ResponseWriter, _ *http.Request) { w.Write(data) }
}

// TestTracksOfDifferentLengths plays a picture with external audio that
// is shorter, longer or has a segment missing.
func TestTracksOfDifferentLengths(t *testing.T) {
	video := func(n int) []string {
		return []string{"init-1", "chunk-1-001", "chunk-1-002", "chunk-1-003", "chunk-1-004"}[:1+n]
	}
	for _, c := range []struct {
		name         string
		video, audio []string
		last, end    time.Duration
	}{
		{"shorter", video(4), []string{"init-2", "chunk-2-001", "chunk-2-002"}, 3960 * time.Millisecond, 3960 * time.Millisecond},
		{"longer", video(2), []string{"init-2", "chunk-2-001", "chunk-2-002", "chunk-2-003", "chunk-2-004"}, 1960 * time.Millisecond, 3900 * time.Millisecond},
		{"gap", video(4), []string{"init-2", "chunk-2-001", "chunk-2-004"}, 3960 * time.Millisecond, 3960 * time.Millisecond},
		{"late", video(4), []string{"init-2", "chunk-2-003", "chunk-2-004"}, 3960 * time.Millisecond, 3960 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			srv := streamServer(t, map[string]http.HandlerFunc{"/v.mp4": join(t, c.video...), "/a.mp4": join(t, c.audio...)})
			ev := &events{}
			p := New(Options{OpenOutput: silent, OnEvent: ev.add, Software: true})
			t.Cleanup(p.Close)
			if _, err := p.OpenSources(Source{Location: srv.URL + "/v.mp4"}, &Source{Location: srv.URL + "/a.mp4"}); err != nil {
				t.Fatal(err)
			}
			p.SetPaused(false)
			keepsTime(t, p, 8*time.Second, ended)
			if d := p.Position() - c.end; absDur(d) > 150*time.Millisecond {
				t.Errorf("ended at %v, want %v", p.Position(), c.end)
			}
			endsOnce(t, p, ev, c.last)
		})
	}
}

// TestStreamsOfDifferentLengths plays an HLS and a DASH stream, whose
// tracks one demuxer reads, with 2 s of audio for 6 s of picture.
func TestStreamsOfDifferentLengths(t *testing.T) {
	files := map[string]string{
		"/dash/short.m3u8": "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"a\",DEFAULT=YES,AUTOSELECT=YES,URI=\"a.m3u8\"\n" +
			"#EXT-X-STREAM-INF:BANDWIDTH=60000,AUDIO=\"a\"\nv.m3u8\n",
		"/dash/a.m3u8": mediaPlaylist(2, 2),
		"/dash/v.m3u8": mediaPlaylist(1, 6),
	}
	mpd, err := os.ReadFile(fixture(t, "dash/manifest.mpd"))
	if err != nil {
		t.Fatal(err)
	}
	// The audio's timeline is the last.
	i := strings.LastIndex(string(mpd), "<SegmentTimeline>")
	j := strings.LastIndex(string(mpd), "</SegmentTimeline>")
	files["/dash/short.mpd"] = string(mpd[:i]) + `<SegmentTimeline><S t="0" d="48000" r="1" />` + string(mpd[j:])
	extra := map[string]http.HandlerFunc{}
	for path, body := range files {
		extra[path] = func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) }
	}
	for _, name := range []string{"short.m3u8", "short.mpd"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ev, heard := &events{}, &sound{}
			p := New(Options{OpenOutput: heard.open, OnEvent: ev.add, Software: true})
			t.Cleanup(p.Close)
			if _, err := p.Open(streamServer(t, extra).URL + "/dash/" + name); err != nil {
				t.Fatal(err)
			}
			until := func(d time.Duration) func(Status) bool {
				return func(s Status) bool { return !p.waitFirst && s.Position >= d }
			}
			p.SetPaused(false)
			keepsTime(t, p, 10*time.Second, until(3*time.Second))
			if n := heard.frames.Load(); n < 48000*3/2 {
				t.Errorf("%d frames of sound", n)
			}
			p.Seek(4500*time.Millisecond, true)
			keepsTime(t, p, 5*time.Second, until(5*time.Second))
			before := heard.frames.Load()
			p.Seek(time.Second, true)
			keepsTime(t, p, 5*time.Second, until(2500*time.Millisecond))
			if n := heard.frames.Load() - before; n < 48000/2 {
				t.Errorf("%d frames of sound after seeking back", n)
			}
			p.Seek(5*time.Second, true)
			keepsTime(t, p, 5*time.Second, ended)
			endsOnce(t, p, ev, 5960*time.Millisecond)
		})
	}
}

// mediaPlaylist lists n segments of dash/'s representation rep.
func mediaPlaylist(rep, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-MAP:URI=\"init-%d.m4s\"\n", rep)
	for i := range n {
		fmt.Fprintf(&b, "#EXTINF:1.0,\nchunk-%d-%03d.m4s\n", rep, i+1)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

// TestTimestampsThatJump plays over a jump of an hour in every track at
// once, which is a break in the source and no gap.
func TestTimestampsThatJump(t *testing.T) {
	jump := func(name string, timescale uint64) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			for _, n := range []string{"init-" + name, "chunk-" + name + "-001", "chunk-" + name + "-002"} {
				b, err := os.ReadFile(fixture(t, "dash/"+n+".m4s"))
				if err != nil {
					t.Error(err)
				}
				if i := bytes.Index(b, []byte("tfdt")); i >= 0 && strings.HasSuffix(n, "002") {
					if b[i+4] != 1 {
						t.Error("a tfdt of 32 bits")
					}
					at := b[i+8 : i+16]
					binary.BigEndian.PutUint64(at, binary.BigEndian.Uint64(at)+3600*timescale)
				}
				w.Write(b)
			}
		}
	}
	srv := streamServer(t, map[string]http.HandlerFunc{"/v.mp4": jump("1", 12800), "/a.mp4": jump("2", 48000)})
	ev, heard := &events{}, &sound{}
	p := New(Options{OpenOutput: heard.open, OnEvent: ev.add, Software: true})
	t.Cleanup(p.Close)
	if _, err := p.OpenSources(Source{Location: srv.URL + "/v.mp4"}, &Source{Location: srv.URL + "/a.mp4"}); err != nil {
		t.Fatal(err)
	}
	p.SetPaused(false)
	run(t, p, 5*time.Second, ended)
	endsOnce(t, p, ev, 3600*time.Second+1960*time.Millisecond)
	if n := heard.frames.Load(); n < 48000*3/2 {
		t.Errorf("%d frames of sound of 2 s", n)
	}
}
