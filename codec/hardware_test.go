package codec

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// hardwareDecoder opens a decoder handing out n frames that decodes H.264
// in hardware, skipping the test on a machine that does not.
func hardwareDecoder(t testing.TB, n int) *Decoder {
	t.Helper()
	d := newDecoder(t, DecoderConfig{HardwareFrames: n})
	f, err := d.DecodeHardware(pcmPicture{mbw: 20, mbh: 12}.unit())
	if errors.Is(err, ErrNotHardware) {
		t.Skipf("no H.264 hardware decoding here: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	f.Release()
	return d
}

func newDecoder(t testing.TB, cfg DecoderConfig) *Decoder {
	t.Helper()
	d, err := NewDecoder(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// checkFrame checks that f holds p's visible samples.
func checkFrame(t *testing.T, f *Frame, p pcmPicture) {
	t.Helper()
	w, h := p.size()
	if f.Format != NV12 || f.Width != w || f.Height != h {
		t.Fatalf("got %v %d×%d, want nv12 %d×%d", f.Format, f.Width, f.Height, w, h)
	}
	y, uv := p.nv12()
	if !bytes.Equal(rows(f.Data, f.Stride, w, h), y) {
		t.Error("the Y plane is not the stream's")
	}
	if !bytes.Equal(rows(f.UV, f.UVStride, (w+1)/2*2, (h+1)/2), uv) {
		t.Error("the UV plane is not the stream's")
	}
}

// checkHardware checks what f says of p's picture, and its samples read
// through its handles where the platform's readHardware can.
func checkHardware(t *testing.T, f *HardwareFrame, p pcmPicture) {
	t.Helper()
	w, h := p.size()
	if f.Kind != hardwareKind() || f.Format != NV12 || f.Width != w || f.Height != h {
		t.Fatalf("got a %v %v %d×%d, want a %v nv12 %d×%d", f.Kind, f.Format, f.Width, f.Height, hardwareKind(), w, h)
	}
	if pl := f.Planes; pl[0].Width < w || pl[0].Height < h || pl[1].Width != (pl[0].Width+1)/2 || pl[1].Height != (pl[0].Height+1)/2 {
		t.Errorf("planes are %+v", pl)
	}
	if f.Kind == HardwareDMABuf {
		for i, pl := range f.Planes {
			if pl.FD < 0 || pl.FourCC == 0 || int(pl.Pitch) < w {
				t.Errorf("plane %d is %+v", i, pl)
			}
		}
	} else if f.Handle == 0 {
		t.Error("the frame has no handle")
	}
	y, uv, ok := readHardware(t, f)
	if !ok {
		return
	}
	wantY, wantUV := p.nv12()
	if !bytes.Equal(y, wantY) {
		t.Error("the frame's luma is not the stream's")
	}
	if !bytes.Equal(uv, wantUV) {
		t.Error("the frame's chroma is not the stream's")
	}
}

var colorCases = []struct {
	name string
	pic  pcmPicture
	want Color
}{
	{"unspecified", pcmPicture{}, Color{MatrixUnspecified, RangeUnspecified, TransferUnspecified, PrimariesUnspecified}},
	{"range only", pcmPicture{signal: true, full: true}, Color{MatrixUnspecified, RangeFull, TransferUnspecified, PrimariesUnspecified}},
	{"601 limited", pcmPicture{signal: true, color: &[3]uint8{6, 6, 6}}, Color{MatrixSMPTE170M, RangeLimited, TransferSMPTE170M, PrimariesSMPTE170M}},
	{"601 full", pcmPicture{signal: true, full: true, color: &[3]uint8{5, 6, 5}}, Color{MatrixBT470BG, RangeFull, TransferSMPTE170M, PrimariesBT470BG}},
	{"709 limited", pcmPicture{signal: true, color: &[3]uint8{1, 1, 1}}, Color{MatrixBT709, RangeLimited, TransferBT709, PrimariesBT709}},
	{"709 full", pcmPicture{signal: true, full: true, color: &[3]uint8{1, 13, 1}}, Color{MatrixBT709, RangeFull, TransferSRGB, PrimariesBT709}},
}

// The color a stream declares is reported, and what it leaves out as
// unspecified, by every way to decode it, and the samples stay as coded.
func TestColor(t *testing.T) {
	for _, c := range colorCases {
		t.Run(c.name, func(t *testing.T) {
			c.pic.mbw, c.pic.mbh = 20, 12
			for _, sw := range []bool{true, false} {
				d := newDecoder(t, DecoderConfig{SoftwareOnly: sw})
				f, err := d.DecodeNV12(c.pic.unit())
				if err != nil || f == nil {
					t.Fatalf("software %v: DecodeNV12 = %v, %v", sw, f, err)
				}
				if f.Color != c.want {
					t.Errorf("software %v: color is %+v, want %+v", sw, f.Color, c.want)
				}
				checkFrame(t, f, c.pic)
			}
			t.Run("hardware", func(t *testing.T) {
				d := hardwareDecoder(t, 1)
				// A decoder of its own, as H.264's color outlives its SPS.
				d.Close()
				d = newDecoder(t, DecoderConfig{HardwareFrames: 1})
				f, err := d.DecodeHardware(c.pic.unit())
				if err != nil {
					t.Fatal(err)
				}
				defer f.Release()
				if f.Color != c.want {
					t.Errorf("color is %+v, want %+v", f.Color, c.want)
				}
				checkHardware(t, f, c.pic)
			})
		})
	}
}

// H.264 parameter sets that change what they say of color change what is
// reported, but ones that stop saying leave the last, as Color documents.
func TestColorChange(t *testing.T) {
	d := newDecoder(t, DecoderConfig{SoftwareOnly: true})
	for i, c := range []struct {
		pic  pcmPicture
		want Color
	}{
		{colorCases[2].pic, colorCases[2].want},
		{colorCases[5].pic, colorCases[5].want},
		{colorCases[0].pic, colorCases[5].want},
	} {
		c.pic.mbw, c.pic.mbh, c.pic.seed = 20, 12, i
		f, err := d.DecodeNV12(c.pic.unit())
		if err != nil || f == nil {
			t.Fatalf("DecodeNV12 = %v, %v", f, err)
		}
		if f.Color != c.want {
			t.Errorf("picture %d: color is %+v, want %+v", i, f.Color, c.want)
		}
	}
}

func TestColorMatrixCoefficients(t *testing.T) {
	for _, m := range []ColorMatrix{MatrixBT709, MatrixBT470BG, MatrixSMPTE170M, MatrixBT2020} {
		if kr, kb, ok := m.Coefficients(); !ok || kr <= kb || kr+kb >= 1 {
			t.Errorf("matrix %d gives %v, %v, %v", m, kr, kb, ok)
		}
	}
	for _, m := range []ColorMatrix{MatrixRGB, MatrixUnspecified, 10} {
		if _, _, ok := m.Coefficients(); ok {
			t.Errorf("matrix %d has coefficients", m)
		}
	}
}

// Hardware frames hold DecodeNV12's pixels, cropped alike.
func TestDecodeHardwarePixels(t *testing.T) {
	hw := hardwareDecoder(t, 2)
	nv12 := newDecoder(t, DecoderConfig{})
	for i, p := range []pcmPicture{
		{mbw: 20, mbh: 12},
		{mbw: 20, mbh: 12, seed: 1},
		{mbw: 40, mbh: 23, h: 360, seed: 2}, // as 1080 rows are coded in 1088
		{mbw: 20, mbh: 15, w: 318, h: 238, seed: 3},
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			f, err := hw.DecodeHardware(p.unit())
			if err != nil {
				t.Fatal(err)
			}
			defer f.Release()
			checkHardware(t, f, p)
			n, err := nv12.DecodeNV12(p.unit())
			if err != nil {
				t.Fatal(err)
			}
			checkFrame(t, n, p)
		})
	}
}

// Every frame allowed can be held through a flush, a decoder falling back
// and its close, keeping its picture, and is released once.
func TestHardwareFrameLifecycle(t *testing.T) {
	// More than the pool of 20 surfaces FFmpeg gives a decoder.
	const n = 24
	d := hardwareDecoder(t, n)
	pic := func(i int) pcmPicture { return pcmPicture{mbw: 20, mbh: 12, seed: i} }
	held := func() int {
		d.held.mu.Lock()
		defer d.held.mu.Unlock()
		return d.held.held
	}
	var frames []*HardwareFrame
	decode := func(i int) {
		t.Helper()
		f, err := d.DecodeHardware(pic(i).unit())
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		frames = append(frames, f)
	}
	for i := range n {
		decode(i)
	}

	// With all held, the unit is left to the caller: other methods decode
	// it, and so does DecodeHardware after a release.
	unit := pic(n).unit()
	if f, err := d.DecodeHardware(unit); f != nil || err != ErrFramesHeld {
		t.Fatalf("with all held DecodeHardware = %v, %v", f, err)
	}
	if f, err := d.DecodeNV12(unit); err != nil {
		t.Fatal(err)
	} else {
		checkFrame(t, f, pic(n))
	}
	frames[0].Release()
	frames[0].Release()
	if got := held(); got != n-1 {
		t.Fatalf("%d frames held after releasing one twice, want %d", got, n-1)
	}
	if f := frames[0]; f.Handle != 0 || f.Planes[0].FD != -1 || f.Planes[1].FD != -1 {
		t.Errorf("a released frame keeps its handles: %+v", f.Planes)
	}
	frames = frames[1:]
	decode(n)
	d.Flush()
	if _, err := d.DecodeHardware(unit); err != ErrFramesHeld {
		t.Fatalf("after a flush DecodeHardware = %v", err)
	}
	for i, f := range frames {
		checkHardware(t, f, pic(i+1))
	}
	if err := d.fallbackToSoftware(); err != nil {
		t.Fatal(err)
	}
	checkHardware(t, frames[0], pic(1))
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.DecodeHardware(unit); err == nil || errors.Is(err, ErrNotHardware) {
		t.Errorf("on a closed decoder DecodeHardware = %v", err)
	}
	for i, f := range frames {
		checkHardware(t, f, pic(i+1))
	}
	// Racing releases give each frame back once.
	var wg sync.WaitGroup
	for _, f := range frames {
		for range 2 {
			wg.Go(f.Release)
		}
	}
	wg.Wait()
	if got := held(); got != 0 {
		t.Errorf("%d frames held after releasing all", got)
	}
}

// Frames are released on another goroutine while the decoder runs.
func TestHardwareFrameReleaseWhileDecoding(t *testing.T) {
	d := hardwareDecoder(t, 4)
	units := make([][]byte, 8)
	for i := range units {
		units[i] = pcmPicture{mbw: 20, mbh: 12, seed: i}.unit()
	}
	frames := make(chan *HardwareFrame, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for f := range frames {
			f.Release()
		}
	}()
	for i := 0; i < 300; {
		f, err := d.DecodeHardware(units[i%len(units)])
		if err == ErrFramesHeld {
			runtime.Gosched()
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		frames <- f
		i++
	}
	close(frames)
	<-done
}

// A decoder without hardware says so before it takes the unit, which
// DecodeNV12 then decodes.
func TestDecodeHardwareInSoftware(t *testing.T) {
	d := newDecoder(t, DecoderConfig{SoftwareOnly: true, HardwareFrames: 1})
	for i := range 3 {
		p := pcmPicture{mbw: 20, mbh: 12, seed: i}
		if f, err := d.DecodeHardware(p.unit()); f != nil || !errors.Is(err, ErrNotHardware) {
			t.Fatalf("DecodeHardware = %v, %v", f, err)
		}
		f, err := d.DecodeNV12(p.unit())
		if err != nil || f == nil {
			t.Fatalf("DecodeNV12 = %v, %v", f, err)
		}
		checkFrame(t, f, p)
	}

	off := newDecoder(t, DecoderConfig{SoftwareOnly: true})
	if _, err := off.DecodeHardware(pcmPicture{mbw: 20, mbh: 12}.unit()); err == nil || errors.Is(err, ErrNotHardware) {
		t.Errorf("without HardwareFrames DecodeHardware = %v", err)
	}
	if _, err := NewDecoder(DecoderConfig{HardwareFrames: -1}); err == nil {
		t.Error("NewDecoder took a negative HardwareFrames")
	}
}

// A picture a hardware decoder gives in memory is not lost, nor decoded
// twice: the next call with its unit returns it, by each method.
func TestDecodeHardwarePicturePending(t *testing.T) {
	d := newDecoder(t, DecoderConfig{SoftwareOnly: true, HardwareFrames: 1})
	// A software decoder taken for a hardware one, which FFmpeg turns into
	// software by itself for streams the hardware does not take.
	d.dec.HWDevice = "test"
	first := pcmPicture{mbw: 20, mbh: 12}
	pend := func(p pcmPicture) {
		t.Helper()
		for range 2 { // asking again neither decodes again nor drops it
			f, err := d.DecodeHardware(p.unit())
			if f != nil || !errors.Is(err, ErrNotHardware) {
				t.Fatalf("DecodeHardware = %v, %v", f, err)
			}
		}
		if d.pending == nil || d.held.held != 0 {
			t.Fatalf("pending %v with %d frames held", d.pending, d.held.held)
		}
	}
	pend(first)
	// Were the unit decoded again, this decoder would fail.
	dec := d.dec
	d.dec = &ffmpeg.Decoder{}
	f, err := d.DecodeNV12(first.unit())
	d.dec = dec
	if err != nil {
		t.Fatal(err)
	}
	checkFrame(t, f, first)

	pend(first)
	var img *image.RGBA
	if img, err = d.Decode(first.unit()); err != nil || img == nil || img.Rect.Dx() != 320 {
		t.Fatalf("Decode = %v, %v", img, err)
	}

	// Another unit drops it, as does a flush.
	next := pcmPicture{mbw: 20, mbh: 12, seed: 1}
	pend(first)
	if f, err = d.DecodeNV12(next.unit()); err != nil {
		t.Fatal(err)
	}
	checkFrame(t, f, next)
	pend(first)
	d.Flush()
	if d.pending != nil {
		t.Error("a flush kept the picture")
	}
	d.dec.HWDevice = ""
}

// A unit hardware decoding fails on turns the decoder into a software one,
// which the caller learns from the error, and later units decode.
func TestDecodeHardwareFallsBack(t *testing.T) {
	d := hardwareDecoder(t, 2)
	slots := func() (held, free int) {
		d.held.mu.Lock()
		defer d.held.mu.Unlock()
		return d.held.held, len(d.held.free)
	}
	kept := pcmPicture{mbw: 20, mbh: 12, seed: 5}
	f, err := d.DecodeHardware(kept.unit())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Release()
	idle, err := d.DecodeHardware(kept.unit())
	if err != nil {
		t.Fatal(err)
	}
	idle.Release()
	if held, free := slots(); held != 1 || free != 1 {
		t.Fatalf("%d frames held and %d slots kept for the next, want 1 and 1", held, free)
	}
	// A slice of a picture parameter set never sent.
	if f, err := d.DecodeHardware([]byte{0, 0, 0, 1, 0x65, 0x88, 0x10, 0x20, 0x30, 0x40}); f != nil || !errors.Is(err, ErrNotHardware) {
		t.Fatalf("DecodeHardware = %v, %v", f, err)
	}
	if d.Hardware() {
		t.Error("the decoder is still a hardware one")
	}
	if held, free := slots(); held != 1 || free != 0 {
		t.Errorf("after falling back %d frames are held and %d slots kept, want 1 and 0", held, free)
	}
	checkHardware(t, f, kept)
	if _, err := d.DecodeNV12([]byte{0, 0, 0, 1, 0x65, 0x88, 0x10, 0x20, 0x30, 0x40}); err == nil {
		t.Error("software decoded the unit without its parameter sets")
	}
	p := pcmPicture{mbw: 20, mbh: 12, seed: 1}
	if _, err := d.DecodeHardware(p.unit()); !errors.Is(err, ErrNotHardware) {
		t.Fatalf("after falling back DecodeHardware = %v", err)
	}
	n, err := d.DecodeNV12(p.unit())
	if err != nil || n == nil {
		t.Fatalf("DecodeNV12 = %v, %v", n, err)
	}
	checkFrame(t, n, p)
	// The software decoder never takes a slot, so none is kept for it.
	f.Release()
	if held, free := slots(); held != 0 || free != 0 {
		t.Errorf("after the last release %d frames are held and %d slots kept", held, free)
	}
}

// Parameter sets changing only the crop leave some decoders' surfaces at
// the size before, which are not handed out as the picture: the unit is
// left to DecodeNV12.
func TestDecodeHardwareCropChange(t *testing.T) {
	d := hardwareDecoder(t, 1)
	for i, h := range []int{184, 176, 192} {
		p := pcmPicture{mbw: 20, mbh: 12, h: h, seed: i}
		f, err := d.DecodeHardware(p.unit())
		if errors.Is(err, ErrNotHardware) {
			t.Logf("%d rows: %v", h, err)
			n, err := d.DecodeNV12(p.unit())
			if err != nil || n == nil {
				t.Fatalf("DecodeNV12 = %v, %v", n, err)
			}
			checkFrame(t, n, p)
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		checkHardware(t, f, p)
		f.Release()
	}
	if !d.Hardware() {
		t.Error("the decoder fell back to software")
	}
}

// 4:2:2 pictures are no NV12 or P010, wherever they decode, and DecodeNV12
// repacks the picture left behind.
func TestDecodeHardware422(t *testing.T) {
	d := hardwareDecoder(t, 1)
	p := pcmPicture{mbw: 20, mbh: 12, chroma422: true}
	f, err := d.DecodeHardware(p.unit())
	if f != nil || !errors.Is(err, ErrNotHardware) {
		t.Fatalf("DecodeHardware = %v, %v", f, err)
	}
	t.Log(err)
	n, err := d.DecodeNV12(p.unit())
	if err != nil || n == nil {
		t.Fatalf("DecodeNV12 = %v, %v", n, err)
	}
	y, _ := p.nv12()
	// swscale's conversion between chroma layouts moves luma a little.
	worst := 0
	for i, v := range rows(n.Data, n.Stride, 320, 192) {
		worst = max(worst, int(v)-int(y[i]), int(y[i])-int(v))
	}
	if worst > 8 {
		t.Errorf("the Y plane differs from the stream's by up to %d", worst)
	}
	// Back to a stream the hardware takes.
	if d.Hardware() {
		p := pcmPicture{mbw: 20, mbh: 12}
		f, err := d.DecodeHardware(p.unit())
		if err != nil {
			t.Fatal(err)
		}
		defer f.Release()
		checkHardware(t, f, p)
	}
}

// 10-bit pictures are P010 frames with their HDR color, holding the samples
// software decodes.
func TestDecodeHardwareP010(t *testing.T) {
	want := Color{MatrixBT2020, RangeLimited, TransferPQ, PrimariesBT2020}
	sw := newDecoder(t, DecoderConfig{Codec: HEVC, SoftwareOnly: true})
	hw := newDecoder(t, DecoderConfig{Codec: HEVC, HardwareFrames: 1})
	var skip error
	pictures := 0
	for i, unit := range hevcUnits(t, "hdr10.mkv") {
		// The clip reorders its frames, so some units give no picture.
		ok, err := sw.receive(unit)
		if err != nil {
			t.Fatalf("unit %d: %v", i, err)
		}
		if ok {
			pictures++
			var n Frame
			if err := sw.toNV12(&n, sw.frame); err != nil {
				t.Fatal(err)
			}
			if n.Color != want {
				t.Fatalf("DecodeNV12's color is %+v, want %+v", n.Color, want)
			}
		}
		if skip != nil {
			continue
		}
		f, err := hw.DecodeHardware(unit)
		if errors.Is(err, ErrNotHardware) {
			skip = err
			continue
		}
		if err != nil || (f != nil) != ok {
			t.Fatalf("unit %d: DecodeHardware = %v, %v, with a picture in software: %v", i, f, err, ok)
		}
		if f == nil {
			continue
		}
		if f.Format != P010 || f.Width != 160 || f.Height != 90 || f.Color != want {
			t.Fatalf("got %v %d×%d of %+v", f.Format, f.Width, f.Height, f.Color)
		}
		if y, uv, ok := readHardware(t, f); ok {
			wantY, wantUV := p010(sw.frame)
			if !bytes.Equal(y, wantY) || !bytes.Equal(uv, wantUV) {
				t.Errorf("unit %d: the frame's samples are not software's", i)
			}
		}
		f.Release()
	}
	if pictures == 0 {
		t.Error("no pictures decoded")
	}
	if skip != nil {
		t.Skipf("no 10-bit HEVC hardware decoding here: %v", skip)
	}
}

// p010 packs f, a yuv420p10le picture, as P010 planes.
func p010(f *ffmpeg.Frame) (y, uv []byte) {
	w, h := f.Width(), f.Height()
	plane := func(i, w, h int) []byte {
		data, stride := f.Plane(i)
		b := rows(unsafe.Slice((*byte)(data), stride*(h-1)+w*2), stride, w*2, h)
		for j := 0; j < len(b); j += 2 {
			v := (uint16(b[j]) | uint16(b[j+1])<<8) << 6
			b[j], b[j+1] = byte(v), byte(v>>8)
		}
		return b
	}
	cb, cr := plane(1, (w+1)/2, (h+1)/2), plane(2, (w+1)/2, (h+1)/2)
	for j := 0; j < len(cb); j += 2 {
		uv = append(uv, cb[j], cb[j+1], cr[j], cr[j+1])
	}
	return plane(0, w, h), uv
}

// hevcUnits are the access units of a clip of testdata, in Annex B format.
func hevcUnits(t *testing.T, clip string) [][]byte {
	t.Helper()
	// NSGO_MEDIA_TESTDATA names testdata where the tests run away from the
	// checkout.
	dir := os.Getenv("NSGO_MEDIA_TESTDATA")
	if dir == "" {
		dir = filepath.Join("..", "testdata")
	}
	in, err := ffmpeg.Open(filepath.Join(dir, clip), nil, new(atomic.Bool))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	pkt := ffmpeg.NewPacket()
	defer pkt.Free()
	var units [][]byte
	for in.Format.ReadPacket(pkt) == nil {
		// The clip repeats its parameter sets at keyframes, and its NAL
		// units follow their lengths.
		b := bytes.Clone(pkt.Data())
		for i := 0; i+4 <= len(b); {
			n := int(b[i])<<24 | int(b[i+1])<<16 | int(b[i+2])<<8 | int(b[i+3])
			copy(b[i:], []byte{0, 0, 0, 1})
			i += 4 + n
		}
		units = append(units, b)
		pkt.Unref()
	}
	if len(units) == 0 {
		t.Fatalf("%s has no packets", clip)
	}
	return units
}

// DecodeNV12Into writes into the caller's planes where they hold the
// picture, keeping their strides and the bytes between rows.
func TestDecodeNV12IntoBuffers(t *testing.T) {
	d := newDecoder(t, DecoderConfig{})
	small, large := pcmPicture{mbw: 8, mbh: 8, h: 126}, pcmPicture{mbw: 20, mbh: 12, seed: 3}
	into := func(p pcmPicture, f *Frame) {
		t.Helper()
		ok, err := d.DecodeNV12Into(p.unit(), f)
		if err != nil || !ok {
			t.Fatalf("DecodeNV12Into = %v, %v", ok, err)
		}
		checkFrame(t, f, p)
	}

	// The zero Frame gets planes, which later pictures reuse.
	var f Frame
	into(large, &f)
	if f.Stride != 320 || f.UVStride != 320 || len(f.Data) != 320*192 || len(f.UV) != 320*96 {
		t.Fatalf("strides %d and %d, %d and %d bytes", f.Stride, f.UVStride, len(f.Data), len(f.UV))
	}
	y, uv := &f.Data[0], &f.UV[0]
	for i := range 3 {
		into(pcmPicture{mbw: 20, mbh: 12, seed: i}, &f)
		into(small, &f)
		if &f.Data[0] != y || &f.UV[0] != uv || f.Stride != 320 || len(f.Data) != 320*192 {
			t.Fatal("the planes were replaced though they hold the picture")
		}
	}

	// Padded rows, in one buffer.
	const stride = 512
	mem := bytes.Repeat([]byte{0xee}, stride*(128+64)+100)
	f = Frame{Data: mem[: stride*128 : stride*128], Stride: stride, UV: mem[stride*128:], UVStride: stride}
	into(small, &f)
	if &f.Data[0] != &mem[0] || &f.UV[0] != &mem[stride*128] || f.Stride != stride || f.UVStride != stride {
		t.Fatal("the padded planes were replaced")
	}
	for r := range 126 {
		if slices.ContainsFunc(mem[r*stride+128:(r+1)*stride], func(b byte) bool { return b != 0xee }) {
			t.Fatalf("the padding of row %d was written", r)
		}
	}

	// One too small for the next picture is replaced and not written,
	// though its capacity would reach into the other plane.
	mem = bytes.Repeat([]byte{0xee}, 1<<20)
	f = Frame{Data: mem[:100], UV: mem[100:]}
	into(large, &f)
	if &f.Data[0] == &mem[0] || &f.UV[0] != &mem[100] || f.Stride != 320 {
		t.Error("the short Y plane was kept, or the UV plane replaced")
	}
	if slices.ContainsFunc(mem[:100], func(b byte) bool { return b != 0xee }) {
		t.Error("the short plane was written")
	}

	// No picture and a failure leave the frame as it was.
	before := f
	if ok, err := d.DecodeNV12Into(nil, &f); ok || err != nil {
		t.Errorf("without a unit DecodeNV12Into = %v, %v", ok, err)
	}
	d.Close()
	if ok, err := d.DecodeNV12Into(small.unit(), &f); ok || err == nil {
		t.Errorf("on a closed decoder DecodeNV12Into = %v, %v", ok, err)
	}
	if &f.Data[0] != &before.Data[0] || f.Width != before.Width {
		t.Error("the frame changed without a picture")
	}
}

// Decoding again into a Frame allocates no planes: 1080p ones are 3 MiB.
func TestDecodeNV12IntoAllocates(t *testing.T) {
	for _, sw := range []bool{true, false} {
		d := newDecoder(t, DecoderConfig{SoftwareOnly: sw})
		unit := pcmPicture{mbw: 120, mbh: 68, h: 1080}.unit()
		var f Frame
		decode := func() {
			if ok, err := d.DecodeNV12Into(unit, &f); err != nil || !ok {
				t.Fatalf("DecodeNV12Into = %v, %v", ok, err)
			}
		}
		decode()
		const n = 20
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range n {
			decode()
		}
		runtime.ReadMemStats(&after)
		per := (after.TotalAlloc - before.TotalAlloc) / n
		t.Logf("software %v (hardware %v): %d bytes allocated a picture", sw, d.Hardware(), per)
		if per > 64<<10 {
			t.Errorf("software %v: %d bytes allocated a picture", sw, per)
		}
	}
}

// BenchmarkDecode compares the ways to get a 1080p picture. The unit's
// samples are raw, so parsing it costs little against what follows.
func BenchmarkDecode(b *testing.B) {
	unit := pcmPicture{mbw: 120, mbh: 68, h: 1080, signal: true, color: &[3]uint8{1, 1, 1}}.unit()
	b.Run("DecodeNV12", func(b *testing.B) {
		d := newDecoder(b, DecoderConfig{})
		b.ReportAllocs()
		for b.Loop() {
			if _, err := d.DecodeNV12(unit); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("DecodeNV12Into", func(b *testing.B) {
		d := newDecoder(b, DecoderConfig{})
		b.ReportAllocs()
		var f Frame
		for b.Loop() {
			if _, err := d.DecodeNV12Into(unit, &f); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("DecodeHardware", func(b *testing.B) {
		d := hardwareDecoder(b, 1)
		b.ReportAllocs()
		for b.Loop() {
			f, err := d.DecodeHardware(unit)
			if err != nil {
				b.Fatal(err)
			}
			f.Release()
		}
	})
}
