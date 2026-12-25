package mediafile

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// videoPackets is the bytes of every packet of the file's first video track, in decoding order, and the track's time base.
func videoPackets(t *testing.T, path string) ([][]byte, ffmpeg.Rational) {
	t.Helper()
	in, err := ffmpeg.Open("file:"+path, nil, new(atomic.Bool))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	idx := -1
	var tb ffmpeg.Rational
	for _, s := range in.Format.Streams() {
		if s.Params().Type() == ffmpeg.MediaVideo && idx < 0 {
			idx, tb = s.Index(), s.TimeBase()
		}
	}
	pkt := ffmpeg.NewPacket()
	defer pkt.Free()
	var out [][]byte
	for in.Format.ReadPacket(pkt) == nil {
		if pkt.StreamIndex() == idx {
			out = append(out, slices.Clone(pkt.Data()))
		}
		pkt.Unref()
	}
	return out, tb
}

// sameRun reports got being a run of want's packets, unchanged and in order.
func sameRun(got, want [][]byte) bool {
	for i := range want {
		if len(want)-i >= len(got) && slices.EqualFunc(got, want[i:i+len(got)], bytes.Equal) {
			return true
		}
	}
	return false
}

func TestTrimsWithoutReencoding(t *testing.T) {
	mustLoad(t)
	const w, h, frames = 320, 240, 150
	// Keyframes every 2 s, at frames 0, 60 and 120: the cut starts halfway through frame 75 and ends halfway through frame 110.
	const first, last = 75, 110
	start, end := frameTime(first)+time.Second/60, frameTime(last)+time.Second/60
	for _, c := range []struct {
		name, file string
		v          VideoStream
	}{
		{"H.264 MP4", "a.mp4", VideoStream{}},
		{"HEVC MP4", "hevc.mp4", VideoStream{Codec: HEVC}},
		{"H.264 MOV", "a.mov", VideoStream{}},
		{"HEVC MOV", "hevc.mov", VideoStream{Codec: HEVC}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			src, dst := filepath.Join(dir, c.file), filepath.Join(dir, "cut"+filepath.Ext(c.file))
			c.v.Width, c.v.Height = w, h
			writeNumbered(t, src, c.v, frames)
			if err := Trim(src, dst, start, end); err != nil {
				t.Fatal(err)
			}
			if names := leftovers(t, dir); len(names) != 2 {
				t.Errorf("the directory holds %v", names)
			}

			r, err := OpenVideo(dst, ReadConfig{})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			info := r.Info()
			if want := end - frameTime(first); !near(info.Duration, want, time.Millisecond) {
				t.Errorf("lasts %v, want %v", info.Duration, want)
			}
			if d := info.Duration - (end - start); d < 0 || d > time.Second/30 {
				t.Errorf("lasts %v, more than a frame from %v", info.Duration, end-start)
			}
			for i := range last - first + 1 {
				img, at, err := r.Frame(frameTime(i))
				if err != nil {
					t.Fatal(err)
				}
				if n := number(img); n != first+i {
					t.Fatalf("at %v frame %d, want %d", frameTime(i), n, first+i)
				}
				if !near(at, frameTime(i), time.Millisecond) {
					t.Fatalf("frame %d starts at %v, want %v", first+i, at, frameTime(i))
				}
			}
			if img, _, err := r.Frame(time.Hour); err != nil || number(img) != last {
				t.Errorf("the last frame is %d (%v), want %d", number(img), err, last)
			}

			got, tb := videoPackets(t, dst)
			want, wantTB := videoPackets(t, src)
			if !sameRun(got, want) {
				t.Errorf("the %d packets are not a run of the source's %d unchanged", len(got), len(want))
			}
			// From the keyframe at frame 60 through frame 110, and the pictures after it that those refer to.
			if len(got) < last-60+1 || len(got) > last-60+5 {
				t.Errorf("%d packets, want %d and a few after", len(got), last-60+1)
			}
			if tb != wantTB {
				t.Errorf("time base %v, want the source's %v", tb, wantTB)
			}
		})
	}
}

func TestTrimsAudio(t *testing.T) {
	mustLoad(t)
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "a.mov"), filepath.Join(dir, "cut.mov")
	const rate = 48000
	vw, err := CreateVideo(src, VideoConfig{
		Video: VideoStream{Width: 160, Height: 120, RateNum: 30},
		Audio: &AudioStream{SampleRate: rate, Channels: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 150 {
		if err := vw.WriteVideo(numbered(i, 160, 120, false)); err != nil {
			t.Fatal(err)
		}
		if err := vw.WriteAudio(tone(rate/30, rate, 2)); err != nil {
			t.Fatal(err)
		}
	}
	if err := vw.Close(); err != nil {
		t.Fatal(err)
	}
	// From the file's start, where the source's edit list hides the encoder's priming samples, and from its middle.
	for _, first := range []int{0, 75} {
		start, end := frameTime(first), frameTime(first+36)
		if err := Trim(src, dst, start, end); err != nil {
			t.Fatal(err)
		}
		w := probe(t, dst)
		if w.audioCodec != "aac" || w.audioRate != rate || w.audioChans != 2 {
			t.Fatalf("audio %s at %d Hz in %d channels, want the source's AAC", w.audioCodec, w.audioRate, w.audioChans)
		}
		if !near(w.videoDuration, end-start, time.Millisecond) {
			t.Errorf("from frame %d the video lasts %v, want %v", first, w.videoDuration, end-start)
		}
		if !near(w.audioStart, 0, time.Millisecond) || !near(w.audioDuration, end-start, time.Millisecond) {
			t.Errorf("from frame %d the audio starts at %v and lasts %v, want 0 and %v", first, w.audioStart, w.audioDuration, end-start)
		}
		pcm, err := DecodeAudio(dst, rate, 2)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := len(pcm)/2, int((end-start)*rate/time.Second); got < want-1024 || got > want+1024 {
			t.Errorf("from frame %d %d samples decode, want about %d", first, got, want)
		}
		if w.frames != 36 {
			t.Errorf("from frame %d %d frames show, want 36", first, w.frames)
		}
		playsFor(t, dst, 2, end-start)
	}
}

// playsFor checks what tells any player how long the MP4 or MOV file at path plays, without a demuxer's reading of it: its header and each of its tracks' edit lists, one edit at the normal rate, last want.
func playsFor(t *testing.T, path string, tracks int, want time.Duration) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	be := binary.BigEndian
	var timescale, movie uint32
	var edits [][]byte
	var walk func(b []byte)
	walk = func(b []byte) {
		for len(b) >= 8 {
			n := int(be.Uint32(b))
			if n < 8 || n > len(b) {
				return // the media data's 64-bit size, or the end
			}
			switch body := b[8:n]; string(b[4:8]) {
			case "moov", "trak", "edts":
				walk(body)
			case "mvhd":
				if body[0] != 0 {
					t.Fatal("a movie header of version 1")
				}
				timescale, movie = be.Uint32(body[12:]), be.Uint32(body[16:])
			case "elst":
				edits = append(edits, body)
			}
			b = b[n:]
		}
	}
	walk(data)
	last := func(d uint32) time.Duration {
		return time.Duration(float64(d) / float64(timescale) * float64(time.Second))
	}
	if d := last(movie); !near(d, want, time.Millisecond) {
		t.Errorf("the movie lasts %v, want %v", d, want)
	}
	if len(edits) != tracks {
		t.Fatalf("%d edit lists, want %d", len(edits), tracks)
	}
	for i, e := range edits {
		if e[0] != 0 || be.Uint32(e[4:]) != 1 {
			t.Fatalf("track %d has the edit list %x, want one edit", i, e)
		}
		if d := last(be.Uint32(e[8:])); !near(d, want, time.Millisecond) || int32(be.Uint32(e[12:])) < 0 || be.Uint32(e[16:]) != 1<<16 {
			t.Errorf("track %d plays %v from %d, want %v", i, d, int32(be.Uint32(e[12:])), want)
		}
	}
}

func TestTrimKeepsRotation(t *testing.T) {
	mustLoad(t)
	dst := filepath.Join(t.TempDir(), "cut.mp4")
	if err := Trim(filepath.Join(testdata(), "rotated.mp4"), dst, 300*time.Millisecond, 700*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	r, err := OpenVideo(dst, ReadConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if info := r.Info(); info.Width != 64 || info.Height != 96 || info.Rotation != 90 || !near(info.Duration, 400*time.Millisecond, time.Second/30) {
		t.Errorf("info %+v, want 64x96 turned 90° for 400ms", info)
	}
}

func TestTrimInPlace(t *testing.T) {
	mustLoad(t)
	path := filepath.Join(t.TempDir(), "a.mp4")
	writeNumbered(t, path, VideoStream{Width: 160, Height: 120}, 90)
	if err := Trim(path, path, frameTime(30), frameTime(60)); err != nil {
		t.Fatal(err)
	}
	r, err := OpenVideo(path, ReadConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	img, _, err := r.Frame(0)
	if err != nil || number(img) != 30 {
		t.Errorf("starts on frame %d (%v), want 30", number(img), err)
	}
	if !near(r.Info().Duration, time.Second, time.Millisecond) {
		t.Errorf("lasts %v, want 1s", r.Info().Duration)
	}
}

func TestTrimRefuses(t *testing.T) {
	mustLoad(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "a.mp4")
	writeNumbered(t, src, VideoStream{Width: 160, Height: 120}, 30)
	for _, c := range []struct {
		dst        string
		start, end time.Duration
		err        string
	}{
		{"cut.webm", 0, time.Second, "MP4 or MOV"},
		{"cut.mkv", 0, time.Second, "MP4 or MOV"},
		{"cut.mp4", time.Second, time.Second, "start < end"},
		{"cut.mp4", -time.Second, time.Second, "start < end"},
		{"cut.mp4", 2 * time.Second, 3 * time.Second, "past the video's end"},
	} {
		err := Trim(src, filepath.Join(dir, c.dst), c.start, c.end)
		if err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("Trim to %s from %v to %v: %v, want an error about %q", c.dst, c.start, c.end, err, c.err)
		}
	}
	if err := Trim(filepath.Join(dir, "missing.mp4"), filepath.Join(dir, "cut.mp4"), 0, time.Second); err == nil {
		t.Error("Trim of a missing file succeeded")
	}
	if names := leftovers(t, dir); len(names) != 1 {
		t.Errorf("the directory holds %v, want only the source", names)
	}
	if _, err := os.Stat(filepath.Join(dir, "cut.mp4")); !os.IsNotExist(err) {
		t.Errorf("a failed trim left a file: %v", err)
	}
}

func TestTrimsAcrossBFrames(t *testing.T) {
	mustLoad(t)
	// rotated.mp4 is 30 frames of x264 at 30 fps in one GOP with B-frame pyramids, so a cut's end needs pictures after it that come before it in decoding order.
	srcPath := filepath.Join(testdata(), "rotated.mp4")
	src, err := OpenVideo(srcPath, ReadConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	// Each cut starts a third of the way into its first frame and ends two thirds of the way into its last, or past the file's end.
	for _, c := range []struct {
		first, last int
		past        bool
	}{{5, 13, false}, {0, 13, false}, {7, 29, false}, {12, 12, false}, {7, 29, true}} {
		start, end := frameTime(c.first)+time.Second/90, frameTime(c.last)+time.Second/45
		want := end - frameTime(c.first)
		if c.past {
			end, want = 2*time.Second, time.Second-frameTime(c.first)
		}
		dst := filepath.Join(t.TempDir(), "cut.mp4")
		if err := Trim(srcPath, dst, start, end); err != nil {
			t.Fatal(err)
		}
		r, err := OpenVideo(dst, ReadConfig{})
		if err != nil {
			t.Fatal(err)
		}
		if d := r.Info().Duration; !near(d, want, time.Millisecond) {
			t.Errorf("frames %d to %d last %v, want %v", c.first, c.last, d, want)
		}
		for i := c.first; i <= c.last; i++ {
			got, at, err := r.Frame(frameTime(i - c.first))
			if err != nil {
				t.Fatal(err)
			}
			wantImg, _, err := src.Frame(frameTime(i))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(pixels(got), pixels(wantImg)) || !near(at, frameTime(i-c.first), time.Millisecond) {
				t.Errorf("frames %d to %d: frame %d at %v differs from the source's", c.first, c.last, i, at)
			}
		}
		if got, _, _ := r.Frame(time.Hour); got != nil {
			if wantImg, _, _ := src.Frame(frameTime(c.last)); !bytes.Equal(pixels(got), pixels(wantImg)) {
				t.Errorf("frames %d to %d end on another frame", c.first, c.last)
			}
		}
		r.Close()
		if w := probe(t, dst); w.frames != c.last-c.first+1 {
			t.Errorf("frames %d to %d: %d show", c.first, c.last, w.frames)
		}
		playsFor(t, dst, 1, want)
		got, _ := videoPackets(t, dst)
		all, _ := videoPackets(t, srcPath)
		if !sameRun(got, all) {
			t.Errorf("frames %d to %d: the packets are not a run of the source's unchanged", c.first, c.last)
		}
	}
}
