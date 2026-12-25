package pipeline

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

var errDriver = errors.New("the driver fails")

// faulty is a hardware decoder whose pictures fail with err once armed,
// from the media time from on.
type faulty struct {
	armed atomic.Bool
	from  time.Duration
	err   error
}

func (f *faulty) fail(pts time.Duration) error {
	if f.armed.Load() && pts >= f.from {
		return f.err
	}
	return nil
}

// openFaulty opens src with hardware decoding that f fails.
func openFaulty(t *testing.T, src string, f *faulty) (*Pipeline, *events, *sound) {
	t.Helper()
	ev, heard := &events{}, &sound{}
	p := New(Options{OpenOutput: heard.open, OnEvent: ev.add, failHardware: f.fail})
	t.Cleanup(p.Close)
	if _, err := p.Open(src); err != nil {
		t.Fatal(err)
	}
	if p.HardwareDevice() == "" {
		t.Fatal("nothing decodes as hardware")
	}
	t.Logf("decoding on %q", p.HardwareDevice())
	return p, ev, heard
}

// waitFallback waits, without ticking, until the decoder gave way.
func waitFallback(t *testing.T, p *Pipeline, ev *events) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ev.has(EventHardware); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no fallback")
		}
	}
	if d := p.HardwareDevice(); d != "" {
		t.Errorf("decoding on %q after the fallback", d)
	}
}

// playsOutFrom plays on from the position from, which must keep time with
// sound where heard is given, to the end of av.mkv.
func playsOutFrom(t *testing.T, p *Pipeline, ev *events, heard *sound, from time.Duration) {
	t.Helper()
	var before int64
	if heard != nil {
		before = heard.frames.Load()
	}
	p.SetPaused(false)
	run(t, p, 5*time.Second, func(Status) bool { return !p.waitFirst })
	if d := p.Position() - from; absDur(d) > 30*time.Millisecond {
		t.Errorf("plays from %v, want %v", p.Position(), from)
	}
	keepsTime(t, p, 5*time.Second, ended)
	endsOnce(t, p, ev, 1960*time.Millisecond)
	if n := ev.count(EventHardware); n != 1 {
		t.Errorf("%d fallbacks reported", n)
	}
	if heard != nil {
		want := 1900*time.Millisecond - from
		if got := time.Duration(heard.frames.Load()-before) * time.Second / 48000; got < want-50*time.Millisecond {
			t.Errorf("%v of sound from %v on, want %v", got, from, want)
		}
	}
}

// TestFallbackWhilePlaying fails hardware decoding as it plays: playback
// goes on from there in software, with its sound.
func TestFallbackWhilePlaying(t *testing.T) {
	for _, c := range []struct {
		name  string
		err   error
		sound bool
	}{
		{"copying a picture fails", errHardware, true},
		{"decoding fails", errDriver, true},
		{"without audio", errHardware, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := &faulty{from: 700 * time.Millisecond, err: c.err}
			f.armed.Store(true)
			p, ev, heard := openFaulty(t, fixture(t, "av.mkv"), f)
			if !c.sound {
				heard = nil
				if err := p.SelectAudio(-1); err != nil {
					t.Fatal(err)
				}
			}
			p.SetPaused(false)
			run(t, p, 5*time.Second, func(Status) bool { return ev.has(EventHardware) })
			at := p.Position()
			if at < 400*time.Millisecond {
				t.Fatalf("fell back at %v already", at)
			}
			playsOutFrom(t, p, ev, heard, at)
		})
	}
}

// TestFallbackWhilePaused pauses as hardware decoding fails: the frame and
// the position stay, and playing goes on from them.
func TestFallbackWhilePaused(t *testing.T) {
	t.Parallel()
	f := &faulty{from: 700 * time.Millisecond, err: errHardware}
	f.armed.Store(true)
	p, ev, heard := openFaulty(t, fixture(t, "av.mkv"), f)
	p.SetPaused(false)
	run(t, p, 5*time.Second, func(Status) bool { return p.Position() > 500*time.Millisecond })
	waitFallback(t, p, ev)
	p.SetPaused(true)
	at, frame := p.Position(), shownPTS(p)
	run(t, p, 5*time.Second, func(Status) bool { return !p.waitFirst })
	for range 40 {
		p.Tick()
		time.Sleep(5 * time.Millisecond)
	}
	if p.Position() != at || shownPTS(p) != frame {
		t.Errorf("paused at %v showing %v, then at %v showing %v", at, frame, p.Position(), shownPTS(p))
	}
	playsOutFrom(t, p, ev, heard, at)
}

// TestFallbackWhileStepping fails hardware decoding for steps while paused,
// forward and backward: the steps still arrive.
func TestFallbackWhileStepping(t *testing.T) {
	for _, n := range []int{12, -3} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			f := &faulty{err: errHardware}
			p, ev, heard := openFaulty(t, fixture(t, "av.mkv"), f)
			p.Seek(800*time.Millisecond, true)
			landsAt(t, p, 800*time.Millisecond)
			f.armed.Store(true)
			p.Step(n)
			want := 800*time.Millisecond + time.Duration(n)*40*time.Millisecond
			run(t, p, 5*time.Second, func(Status) bool { return p.steps == 0 && !p.waitFirst && p.filling == 0 })
			if got := shownPTS(p); absDur(got-want) > 5*time.Millisecond {
				t.Errorf("%d steps show %v, want %v", n, got, want)
			}
			if !ev.has(EventHardware) {
				t.Fatal("no fallback")
			}
			playsOutFrom(t, p, ev, heard, want)
		})
	}
}

// TestFallbackWhileSeeking fails hardware decoding within a seek, which
// still lands, and with another seek asked for before the fallback was
// noticed, which the fallback leaves alone.
func TestFallbackWhileSeeking(t *testing.T) {
	for _, c := range []struct {
		name          string
		exact, again  bool
		first, want   time.Duration
		pausedAtFirst bool
	}{
		{name: "exact", exact: true, first: 1200 * time.Millisecond, want: 1200 * time.Millisecond},
		{name: "to a keyframe", first: 1300 * time.Millisecond, want: time.Second},
		{name: "paused", exact: true, first: 1200 * time.Millisecond, want: 1200 * time.Millisecond, pausedAtFirst: true},
		{name: "and seeking again", exact: true, again: true, first: 1200 * time.Millisecond, want: 400 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := &faulty{err: errHardware}
			p, ev, heard := openFaulty(t, fixture(t, "av.mkv"), f)
			if !c.pausedAtFirst {
				p.SetPaused(false)
				run(t, p, 5*time.Second, func(Status) bool { return p.Position() > 100*time.Millisecond })
			}
			f.armed.Store(true)
			p.Seek(c.first, c.exact)
			waitFallback(t, p, ev)
			if c.again {
				p.Seek(c.want, true)
			}
			gen := p.genA.Load()
			playsOutFrom(t, p, ev, heard, c.want)
			if c.again && p.genA.Load() != gen {
				t.Error("the fallback seeked over the later seek")
			}
		})
	}
}

// TestFallbackWhileBuffering fails hardware decoding of the first pictures
// read after the source stalled.
func TestFallbackWhileBuffering(t *testing.T) {
	root, err := filepath.Abs(testdata())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(root)))
	t.Cleanup(srv.Close)
	b := blockReads(t, 40000)
	f := &faulty{err: errHardware}
	p, ev, heard := openFaulty(t, srv.URL+"/av.mkv", f)
	t.Cleanup(b.release)
	p.SetPaused(false)
	st := run(t, p, 5*time.Second, func(s Status) bool { return s.Buffering })
	f.armed.Store(true)
	b.release()
	waitFallback(t, p, ev)
	if !p.buffering {
		t.Fatal("no longer buffering")
	}
	playsOutFrom(t, p, ev, heard, st.Position)
}

// TestPositionWhereItBegins seeks to a keyframe and steps before playing:
// the first position is that of the frame shown, whose successors all show.
func TestPositionWhereItBegins(t *testing.T) {
	for _, c := range []struct {
		name string
		seek time.Duration
		step int
		want time.Duration
	}{
		{"keyframe", 1300 * time.Millisecond, 0, time.Second},
		{"steps", 1300 * time.Millisecond, 3, 1120 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p := open(t, fixture(t, "av.mkv"), nil)
			p.Seek(c.seek, false)
			run(t, p, 5*time.Second, func(Status) bool { return !p.waitFirst })
			p.Step(c.step)
			run(t, p, 5*time.Second, func(Status) bool { return p.steps == 0 })
			last := shownPTS(p)
			if last != c.want {
				t.Fatalf("shows %v, want %v", last, c.want)
			}
			p.SetPaused(false)
			if at := p.Tick().Position; absDur(at-c.want) > 30*time.Millisecond {
				t.Errorf("plays from %v, want %v", at, c.want)
			}
			run(t, p, 5*time.Second, func(s Status) bool {
				if s.Frame != nil {
					if d := shownPTS(p) - last; d > 60*time.Millisecond {
						t.Errorf("frame %v after %v", shownPTS(p), last)
					}
					last = shownPTS(p)
				}
				return s.Position > c.want+300*time.Millisecond
			})
		})
	}
}

// TestNoAudioAtOnce turns the audio off as the workers start.
func TestNoAudioAtOnce(t *testing.T) {
	for range 20 {
		p := New(Options{OpenOutput: silent, Software: true})
		if _, err := p.Open(fixture(t, "av.mkv")); err != nil {
			t.Fatal(err)
		}
		if err := p.SelectAudio(-1); err != nil {
			t.Fatal(err)
		}
		p.Close()
	}
}
