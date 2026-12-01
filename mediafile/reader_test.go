package mediafile

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"io"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// numbered is the i-th frame of a numbered clip: fill, or with alpha
// alphaFill's left half and a transparent right half, with i in binary
// as a row of 8 opaque blocks, white for a one and black for a zero.
func numbered(i, w, h int, alpha bool) image.Image {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			switch {
			case !alpha:
				img.SetNRGBA(x, y, color.NRGBA{fill.R, fill.G, fill.B, 255})
			case x < w/2:
				img.SetNRGBA(x, y, alphaFill)
			}
		}
	}
	for b := range 8 {
		c := color.NRGBA{0, 0, 0, 255}
		if i>>b&1 == 1 {
			c = color.NRGBA{255, 255, 255, 255}
		}
		for y := 8; y < 24; y++ {
			for x := 8 + b*16; x < 8+b*16+16; x++ {
				img.SetNRGBA(x, y, c)
			}
		}
	}
	return img
}

// number reads numbered's i back from a decoded picture.
func number(img image.Image) int {
	var i int
	for b := range 8 {
		if r, _, _, _ := img.At(8+b*16+8, 16).RGBA(); r > 0x8000 {
			i |= 1 << b
		}
	}
	return i
}

// pixels is img's bytes.
func pixels(img image.Image) []byte {
	switch img := img.(type) {
	case *image.RGBA:
		return img.Pix
	case *image.NRGBA:
		return img.Pix
	}
	return nil
}

// writeNumbered writes a numbered clip of frames at 30 fps.
func writeNumbered(t *testing.T, path string, v VideoStream, frames int) {
	t.Helper()
	v.RateNum = 30
	vw, err := CreateVideo(path, VideoConfig{Video: v})
	if err != nil {
		if strings.Contains(err.Error(), "no hevc encoder opened") {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	abortOnFailure(t, vw)
	for i := range frames {
		if err := vw.WriteVideo(numbered(i, v.Width, v.Height, v.Alpha)); err != nil {
			t.Fatal(err)
		}
	}
	if err := vw.Close(); err != nil {
		t.Fatal(err)
	}
}

// frameTime is the i-th frame's time at 30 fps, rounded down to the
// nanosecond as a caller computes it.
func frameTime(i int) time.Duration { return time.Duration(i) * time.Second / 30 }

func TestReadsExactFrames(t *testing.T) {
	mustLoad(t)
	const w, h, frames = 320, 240, 150
	for _, c := range []struct {
		name, file string
		v          VideoStream
		codec      string
	}{
		{"H.264 MP4", "a.mp4", VideoStream{}, "h264"},
		{"HEVC MP4", "hevc.mp4", VideoStream{Codec: HEVC}, "hevc"},
		{"ProRes MOV", "a.mov", VideoStream{Codec: ProRes}, "prores"},
		{"VP9 WebM", "a.webm", VideoStream{}, "vp9"},
		{"ProRes 4444 MOV with alpha", "alpha.mov", VideoStream{Codec: ProRes4444, Alpha: true}, "prores"},
		{"VP9 WebM with alpha", "alpha.webm", VideoStream{Alpha: true}, "vp9"},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), c.file)
			c.v.Width, c.v.Height = w, h
			writeNumbered(t, path, c.v, frames)
			r, err := OpenVideo(path, ReadConfig{})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			info := r.Info()
			want := VideoInfo{Codec: c.codec, Width: w, Height: h, RateNum: 30, RateDen: 1, Duration: 5 * time.Second, Alpha: c.v.Alpha}
			if !near(info.Duration, want.Duration, 34*time.Millisecond) {
				t.Errorf("lasts %v, want %v", info.Duration, want.Duration)
			}
			info.Duration = want.Duration
			if info != want {
				t.Errorf("info %+v, want %+v", info, want)
			}
			if r.Hardware() != "" {
				t.Errorf("decodes on %s without asking", r.Hardware())
			}

			// In order, each frame at its start and halfway through it.
			seq := make([][]byte, frames)
			for i := range frames {
				for _, at := range []time.Duration{frameTime(i), frameTime(i) + time.Second/60} {
					img, start, err := r.Frame(at)
					if err != nil {
						t.Fatal(err)
					}
					if n := number(img); n != i {
						t.Fatalf("at %v frame %d, want %d", at, n, i)
					}
					if !near(start, frameTime(i), time.Millisecond) {
						t.Fatalf("at %v the frame starts at %v, want %v", at, start, frameTime(i))
					}
					if _, ok := img.(*image.NRGBA); ok != c.v.Alpha {
						t.Fatalf("a %T", img)
					}
					if seq[i] == nil {
						seq[i] = pixels(img)
					} else if !bytes.Equal(seq[i], pixels(img)) {
						t.Fatalf("frame %d changed within its time", i)
					}
				}
			}
			if c.v.Alpha {
				img, _, _ := r.Frame(0)
				a := img.(*image.NRGBA)
				if p := a.NRGBAAt(w/4, h/2); !near(time.Duration(p.A), time.Duration(alphaFill.A), 6) || !near(time.Duration(p.B), time.Duration(alphaFill.B), 12) {
					t.Errorf("the left half is %v, want %v", p, alphaFill)
				}
				if p := a.NRGBAAt(w*3/4, h/2); p.A > 4 {
					t.Errorf("the right half is %v, want transparent", p)
				}
				if p := a.NRGBAAt(16, 16); p.A < 250 {
					t.Errorf("a block is %v, want opaque", p)
				}
			}

			// Backward and at random, the same pixels as in order.
			order := make([]int, 0, 2*frames)
			for i := frames - 1; i >= 0; i -= 7 {
				order = append(order, i)
			}
			rnd := rand.New(rand.NewPCG(1, 2))
			for range frames {
				order = append(order, rnd.IntN(frames))
			}
			for _, i := range order {
				img, _, err := r.Frame(frameTime(i))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(pixels(img), seq[i]) {
					t.Fatalf("frame %d read out of order is frame %d or differs", i, number(img))
				}
			}

			// Before the first and after the last.
			for at, i := range map[time.Duration]int{-time.Second: 0, time.Hour: frames - 1, 5 * time.Second: frames - 1} {
				img, _, err := r.Frame(at)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(pixels(img), seq[i]) {
					t.Errorf("at %v frame %d, want %d", at, number(img), i)
				}
			}

			// A picture is the caller's.
			img, _, _ := r.Frame(0)
			clear(pixels(img))
			if img, _, _ = r.Frame(0); !bytes.Equal(pixels(img), seq[0]) {
				t.Error("changing a picture changed the next")
			}

			// Next goes on from the picture Frame returned.
			if _, _, err := r.Frame(frameTime(100)); err != nil {
				t.Fatal(err)
			}
			img, start, err := r.Next()
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(pixels(img), seq[101]) || !near(start, frameTime(101), time.Millisecond) {
				t.Errorf("Next after frame 100 gave frame %d at %v, want 101", number(img), start)
			}

			// Next alone, on a reader of its own, gives every frame once in order with its time and the same pixels, then io.EOF.
			n, err := OpenVideo(path, ReadConfig{})
			if err != nil {
				t.Fatal(err)
			}
			defer n.Close()
			for i := range frames {
				img, start, err := n.Next()
				if err != nil {
					t.Fatalf("Next for frame %d: %v", i, err)
				}
				if !near(start, frameTime(i), time.Millisecond) {
					t.Fatalf("Next gave a frame at %v, want %v", start, frameTime(i))
				}
				if !bytes.Equal(pixels(img), seq[i]) {
					t.Fatalf("Next gave frame %d, want %d's pixels", number(img), i)
				}
			}
			for range 2 {
				if _, _, err := n.Next(); err != io.EOF {
					t.Fatalf("Next after the last: %v, want io.EOF", err)
				}
			}
		})
	}
}

func TestHardwareMatchesSoftware(t *testing.T) {
	mustLoad(t)
	const w, h, frames = 320, 240, 90
	for _, c := range []struct{ name, file, codec string }{
		{"H.264", "a.mp4", H264},
		{"HEVC", "hevc.mp4", HEVC},
		{"10-bit HEVC", "hdr10.mkv", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(testdata(), c.file)
			if c.codec != "" {
				path = filepath.Join(t.TempDir(), c.file)
				writeNumbered(t, path, VideoStream{Codec: c.codec, Width: w, Height: h}, frames)
			}
			ts := timestamps(t, path)
			hw, err := OpenVideo(path, ReadConfig{Hardware: true})
			if err != nil {
				t.Fatal(err)
			}
			defer hw.Close()
			if hw.Hardware() == "" {
				t.Skip("no hardware decoder opened")
			}
			sw, err := OpenVideo(path, ReadConfig{})
			if err != nil {
				t.Fatal(err)
			}
			defer sw.Close()
			order := []int{len(ts) - 1, len(ts) / 8, len(ts) / 2, 0}
			for i := range ts {
				order = append(order, i)
			}
			for _, i := range order {
				a, _, err := hw.Frame(ts[i])
				if err != nil {
					t.Fatal(err)
				}
				b, _, err := sw.Frame(ts[i])
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(pixels(a), pixels(b)) {
					t.Fatalf("frame %d on %s differs from software's", i, hw.Hardware())
				}
			}
			// In order through Next, from the first.
			if _, _, err := hw.Frame(0); err != nil {
				t.Fatal(err)
			}
			if _, _, err := sw.Frame(0); err != nil {
				t.Fatal(err)
			}
			for i := 1; i < len(ts); i++ {
				a, at, err := hw.Next()
				if err != nil {
					t.Fatal(err)
				}
				b, _, err := sw.Next()
				if err != nil {
					t.Fatal(err)
				}
				if at != ts[i] || !bytes.Equal(pixels(a), pixels(b)) {
					t.Fatalf("Next's frame %d at %v on %s differs from software's", i, at, hw.Hardware())
				}
			}
			if hw.Hardware() == "" {
				t.Fatal("the hardware decoder gave way to software")
			}
			t.Logf("%s matched software", hw.Hardware())
		})
	}
}

// timestamps are the times of a file's video pictures, decoded in order.
func timestamps(t *testing.T, path string) []time.Duration {
	t.Helper()
	in, err := ffmpeg.Open(path, nil, new(atomic.Bool))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	var st *ffmpeg.Stream
	for _, s := range in.Format.Streams() {
		if s.Params().Type() == ffmpeg.MediaVideo {
			st = s
			break
		}
	}
	dec, err := ffmpeg.NewDecoder(st.Params(), st.TimeBase(), 0, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	pkt, f := ffmpeg.NewPacket(), ffmpeg.NewFrame()
	defer pkt.Free()
	defer f.Free()
	var ts []time.Duration
	receive := func() {
		for dec.Receive(f) == nil {
			ts = append(ts, st.TimeBase().Duration(f.BestEffortTimestamp()-st.StartTime()))
			f.Unref()
		}
	}
	for in.Format.ReadPacket(pkt) == nil {
		if pkt.StreamIndex() == st.Index() {
			dec.Send(pkt)
			receive()
		}
		pkt.Unref()
	}
	dec.Send(nil)
	receive()
	return ts
}

func TestReadsVariableRate(t *testing.T) {
	mustLoad(t)
	path := filepath.Join(testdata(), "vfr.mkv")
	ts := timestamps(t, path)
	r, err := OpenVideo(path, ReadConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// The frame starting at or before at, rounded to Matroska's
	// milliseconds.
	want := func(at time.Duration) time.Duration {
		i, _ := slices.BinarySearch(ts, at.Round(time.Millisecond)+1)
		return ts[max(i-1, 0)]
	}
	seq := map[time.Duration][]byte{}
	for at := time.Duration(0); at < 2100*time.Millisecond; at += 5 * time.Millisecond {
		img, start, err := r.Frame(at)
		if err != nil {
			t.Fatal(err)
		}
		if start != want(at) {
			t.Fatalf("at %v the frame of %v, want %v", at, start, want(at))
		}
		seq[start] = pixels(img)
	}
	if len(seq) != len(ts) {
		t.Errorf("read %d frames of %d", len(seq), len(ts))
	}
	rnd := rand.New(rand.NewPCG(3, 4))
	for range 200 {
		at := time.Duration(rnd.Int64N(int64(2 * time.Second)))
		img, start, err := r.Frame(at)
		if err != nil {
			t.Fatal(err)
		}
		if start != want(at) || !bytes.Equal(pixels(img), seq[start]) {
			t.Fatalf("at %v the frame of %v, want %v's pixels", at, start, want(at))
		}
	}

	// Next from the start gives each picture's time once.
	n, err := OpenVideo(path, ReadConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	var got []time.Duration
	for {
		img, start, err := n.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if want, ok := seq[start]; ok && !bytes.Equal(pixels(img), want) {
			t.Fatalf("Next's frame of %v differs from Frame's", start)
		}
		got = append(got, start)
	}
	if !slices.Equal(got, ts) {
		t.Errorf("Next gave the frames of %v, want %v", got, ts)
	}
}

func TestReadsAtMaxWidth(t *testing.T) {
	mustLoad(t)
	const w, h, frames = 3840, 2160, 8
	path := filepath.Join(t.TempDir(), "4k.mp4")
	writeNumbered(t, path, VideoStream{Width: w, Height: h}, frames)
	r, err := OpenVideo(path, ReadConfig{MaxWidth: 640})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if info := r.Info(); info.Width != 640 || info.Height != 360 {
		t.Errorf("info %dx%d, want 640x360", info.Width, info.Height)
	}
	check := func(how string, img image.Image) {
		t.Helper()
		if b := img.Bounds(); b.Dx() != 640 || b.Dy() != 360 {
			t.Fatalf("%s gave a %v picture, want 640x360", how, b)
		}
		c := img.(*image.RGBA).RGBAAt(320, 240)
		if !near(time.Duration(c.R), time.Duration(fill.R), 6) || !near(time.Duration(c.G), time.Duration(fill.G), 6) || !near(time.Duration(c.B), time.Duration(fill.B), 6) {
			t.Fatalf("%s gave %v, want %v", how, c, fill)
		}
	}
	seq := make([][]byte, frames)
	for i := range frames {
		img, start, err := r.Next()
		if err != nil {
			t.Fatal(err)
		}
		if !near(start, frameTime(i), time.Millisecond) {
			t.Fatalf("Next gave a frame at %v, want %v", start, frameTime(i))
		}
		check("Next", img)
		seq[i] = pixels(img)
	}
	if _, _, err := r.Next(); err != io.EOF {
		t.Errorf("Next after the last: %v, want io.EOF", err)
	}
	for _, i := range []int{3, 0, frames - 1} {
		img, _, err := r.Frame(frameTime(i))
		if err != nil {
			t.Fatal(err)
		}
		check("Frame", img)
		if !bytes.Equal(pixels(img), seq[i]) {
			t.Errorf("Frame's frame %d differs from Next's", i)
		}
	}

	// A wider maximum keeps the size.
	wide, err := OpenVideo(path, ReadConfig{MaxWidth: 4096})
	if err != nil {
		t.Fatal(err)
	}
	defer wide.Close()
	if info := wide.Info(); info.Width != w || info.Height != h {
		t.Errorf("under a wider maximum info %dx%d, want %dx%d", info.Width, info.Height, w, h)
	}
	img, _, err := wide.Frame(0)
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != w || b.Dy() != h {
		t.Errorf("under a wider maximum a %v picture, want %dx%d", b, w, h)
	}

	// The width is the upright picture's.
	rot, err := OpenVideo(filepath.Join(testdata(), "rotated.mp4"), ReadConfig{MaxWidth: 32})
	if err != nil {
		t.Fatal(err)
	}
	defer rot.Close()
	if info := rot.Info(); info.Width != 32 || info.Height != 48 {
		t.Errorf("turned info %dx%d, want 32x48", info.Width, info.Height)
	}
	if img, _, err = rot.Next(); err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 32 || b.Dy() != 48 {
		t.Errorf("a turned %v picture, want 32x48", b)
	}

	if _, err := OpenVideo(path, ReadConfig{MaxWidth: -1}); err == nil {
		t.Error("a negative maximum width opened")
	}
}

func TestReadsRotated(t *testing.T) {
	mustLoad(t)
	r, err := OpenVideo(filepath.Join(testdata(), "rotated.mp4"), ReadConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if info := r.Info(); info.Width != 64 || info.Height != 96 || info.Rotation != 90 {
		t.Errorf("info %+v, want 64x96 turned 90°", info)
	}
	img, _, err := r.Frame(500 * time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 64 || b.Dy() != 96 {
		t.Errorf("a %v picture, want 64x96", b)
	}
}

func TestReadsConcurrently(t *testing.T) {
	mustLoad(t)
	const w, h, frames = 160, 96, 60
	path := filepath.Join(t.TempDir(), "a.mp4")
	writeNumbered(t, path, VideoStream{Width: w, Height: h}, frames)
	shared, err := OpenVideo(path, ReadConfig{})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := range 4 {
		wg.Add(2)
		// A reader of its own, and one shared.
		go func() {
			defer wg.Done()
			r, err := OpenVideo(path, ReadConfig{})
			if err != nil {
				errs <- err
				return
			}
			defer r.Close()
			for i := g; i < frames; i += 3 {
				if img, _, err := r.Frame(frameTime(i)); err != nil || number(img) != i {
					errs <- errors.New("a reader of its own gave a wrong frame")
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for i := frames - 1 - g; i >= 0; i -= 5 {
				if img, _, err := shared.Frame(frameTime(i)); err != nil || number(img) != i {
					errs <- errors.New("a shared reader gave a wrong frame")
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if err := shared.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := shared.Frame(0); !errors.Is(err, ErrReaderClosed) {
		t.Errorf("Frame after Close: %v", err)
	}
	if _, err := OpenVideo(filepath.Join(testdata(), "sub.srt"), ReadConfig{}); err == nil {
		t.Error("a file without video opened")
	}
}
