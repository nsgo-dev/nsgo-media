package mediafile

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"math"
	"path/filepath"
	"slices"
	"testing"
	"time"
	"unsafe"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// gradient is an opaque test picture whose colour changes smoothly across it, so 4:2:0 chroma loses little of it.
func gradient(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, color.RGBA{uint8(40 + x*170/w), uint8(30 + y*190/h), uint8(200 - (x+y)*150/(w+h)), 255})
		}
	}
	return img
}

// pad is the 4-byte pixels of img in rows of stride bytes, swizzled to BGRA when bgra, with every byte between rows and the X of BGRX, when x is not 0, set to junk.
func pad(img *image.RGBA, stride int, bgra bool, x byte) []byte {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	buf := make([]byte, stride*h)
	for i := range buf {
		buf[i] = 0xab
	}
	for y := range h {
		src, dst := img.Pix[y*img.Stride:][:w*4], buf[y*stride:][:w*4]
		copy(dst, src)
		for i := 0; i < len(dst); i += 4 {
			if bgra {
				dst[i], dst[i+2] = dst[i+2], dst[i]
			}
			if x != 0 {
				dst[i+3] = x
			}
		}
	}
	return buf
}

// nv12 is img in BT.709's limited range as separate Y and UV planes in rows of stride bytes, the bytes past each row set to junk.
func nv12(img *image.RGBA, stride int) (y, uv []byte) {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	y, uv = make([]byte, stride*h), make([]byte, stride*h/2)
	for i := range y {
		y[i] = 0xab
	}
	for i := range uv {
		uv[i] = 0xab
	}
	const kr, kb = 0.2126, 0.0722
	luma := func(c color.RGBA) float64 {
		return kr*float64(c.R) + (1-kr-kb)*float64(c.G) + kb*float64(c.B)
	}
	for row := range h {
		for x := range w {
			y[row*stride+x] = uint8(math.Round(16 + 219*luma(img.RGBAAt(x, row))/255))
		}
	}
	for row := range h / 2 {
		for x := range w / 2 {
			var cb, cr float64
			for _, p := range [4]image.Point{{0, 0}, {1, 0}, {0, 1}, {1, 1}} {
				c := img.RGBAAt(2*x+p.X, 2*row+p.Y)
				l := luma(c)
				cb += (float64(c.B) - l) / (2 * (1 - kb)) / 4
				cr += (float64(c.R) - l) / (2 * (1 - kr)) / 4
			}
			uv[row*stride+2*x] = uint8(math.Round(128 + 224*cb/255))
			uv[row*stride+2*x+1] = uint8(math.Round(128 + 224*cr/255))
		}
	}
	return y, uv
}

// writeOne writes one frame to an H.264 MP4 and returns the planes the encoder was given and what probe reads back.
func writeOne(t *testing.T, w, h int, write func(*VideoWriter) error) ([3][]byte, written) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "a.mp4")
	vw, err := CreateVideo(path, VideoConfig{Video: VideoStream{Width: w, Height: h, RateNum: 30, Quality: 95}})
	if err != nil {
		t.Fatal(err)
	}
	if err := write(vw); err != nil {
		vw.Abort()
		t.Fatal(err)
	}
	given := planes(t, vw.video.frame, w, h)
	if err := vw.Close(); err != nil {
		t.Fatal(err)
	}
	return given, probe(t, path)
}

// planes are copies of the Y, U and V planes of f, a w×h picture in NV12 or planar 4:2:0, as H.264's encoders take, without the bytes past each row.
func planes(t *testing.T, f *ffmpeg.Frame, w, h int) (p [3][]byte) {
	t.Helper()
	// each is the w by h samples of a plane that holds one every step bytes, from its byte at.
	each := func(plane, at, step, w, h int) (dst []byte) {
		data, stride := f.Plane(plane)
		for y := range h {
			row := unsafe.Slice((*byte)(unsafe.Add(data, y*stride)), w*step)
			for x := at; x < len(row); x += step {
				dst = append(dst, row[x])
			}
		}
		return dst
	}
	p[0] = each(0, 0, 1, w, h)
	switch name := ffmpeg.PixelFormatName(f.Format()); name {
	case "nv12":
		p[1], p[2] = each(1, 0, 2, w/2, h/2), each(1, 1, 2, w/2, h/2)
	case "yuv420p":
		p[1], p[2] = each(1, 0, 1, w/2, h/2), each(2, 0, 1, w/2, h/2)
	default:
		t.Fatalf("the encoder takes %s", name)
	}
	return p
}

// difference is the mean and largest difference between two pictures' bytes.
func difference(a, b []byte) (mean float64, most int) {
	var sum int
	for i := range a {
		d := int(a[i]) - int(b[i])
		if d < 0 {
			d = -d
		}
		sum += d
		most = max(most, d)
	}
	return float64(sum) / float64(len(a)), most
}

// TestWriteFrameMatchesWriteVideo writes the same picture as each pixel format in rows padded as capture APIs give them, and as the *image.RGBA a caller swizzles into for WriteVideo, and finds the encoder given the same picture but for rounding. A wrong range, matrix or stride in one of them moves samples by 3 or more. The decoded pictures are compared only on average: rounding in its input changes what a lossy encoder drops, so single samples of two files stray further apart than either does from its own input.
func TestWriteFrameMatchesWriteVideo(t *testing.T) {
	mustLoad(t)
	const w, h, stride = 320, 240, 320*4 + 64
	img := gradient(w, h)
	wantGiven, want := writeOne(t, w, h, func(vw *VideoWriter) error {
		t.Logf("encoder %s (hardware %v)", vw.Encoder(), vw.Hardware())
		return vw.WriteVideo(img)
	})
	y, uv := nv12(img, w+32)
	contiguous := append(append([]byte(nil), y...), uv...)
	for _, c := range []struct {
		name string
		f    Frame
		// mean is the largest mean difference of the decoded pictures taken: the same bytes reach swscale but for NV12, which the test converts itself.
		mean float64
	}{
		{"BGRA", Frame{Format: BGRA, Width: w, Height: h, Data: pad(img, stride, true, 0), Stride: stride}, 0.5},
		{"BGRX with junk in X", Frame{Format: BGRX, Width: w, Height: h, Data: pad(img, stride, true, 0x11), Stride: stride}, 0.5},
		{"RGBA", Frame{Format: RGBA, Width: w, Height: h, Data: pad(img, stride, false, 0), Stride: stride}, 0.5},
		{"BGRA without padding", Frame{Format: BGRA, Width: w, Height: h, Data: pad(img, w*4, true, 0)}, 0.5},
		{"NV12 in two planes", Frame{Format: NV12, Width: w, Height: h, Data: y, Stride: w + 32, UV: uv}, 1.5},
		{"NV12 in one buffer", Frame{Format: NV12, Width: w, Height: h, Data: contiguous, Stride: w + 32}, 1.5},
	} {
		t.Run(c.name, func(t *testing.T) {
			given, got := writeOne(t, w, h, func(vw *VideoWriter) error { return vw.WriteFrame(c.f) })
			for i, plane := range []string{"Y", "U", "V"} {
				mean, most := difference(given[i], wantGiven[i])
				t.Logf("%s given to the encoder: mean difference %.3f, largest %d", plane, mean, most)
				if most > 1 {
					t.Errorf("the encoder was given %s up to %d apart from WriteVideo's, want at most 1", plane, most)
				}
			}
			mean, most := difference(got.first, want.first)
			t.Logf("decoded: mean difference %.3f, largest %d", mean, most)
			if mean > c.mean {
				t.Errorf("decoded %.3f apart on average from WriteVideo's picture, want at most %v", mean, c.mean)
			}
		})
	}
}

// TestWriteFrameAlpha writes every pixel format and WriteVideo's frames into one ProRes 4444 file with alpha, whose intra-only frames each decode on their own: premultiplied BGRA and RGBA come back straight, and BGRX's junk and NV12 opaque.
func TestWriteFrameAlpha(t *testing.T) {
	mustLoad(t)
	const w, h, stride = 64, 48, 64*4 + 16
	straight := frame(0, w, h, true).(*image.NRGBA)
	pre := image.NewRGBA(straight.Rect)
	premultiply(pre.Pix, straight.Pix)
	opaque := gradient(w, h)
	y, uv := nv12(opaque, w)
	frames := []struct {
		name  string
		write func(*VideoWriter) error
		alpha bool // the frame has alphaFill's left half and a transparent right half; else it is opaque
	}{
		{"BGRA", func(vw *VideoWriter) error {
			return vw.WriteFrame(Frame{Format: BGRA, Width: w, Height: h, Data: pad(pre, stride, true, 0), Stride: stride})
		}, true},
		{"RGBA", func(vw *VideoWriter) error {
			return vw.WriteFrame(Frame{Format: RGBA, Width: w, Height: h, Data: pad(pre, stride, false, 0), Stride: stride})
		}, true},
		{"BGRX", func(vw *VideoWriter) error {
			return vw.WriteFrame(Frame{Format: BGRX, Width: w, Height: h, Data: pad(opaque, stride, true, 0x11), Stride: stride})
		}, false},
		{"NV12", func(vw *VideoWriter) error {
			return vw.WriteFrame(Frame{Format: NV12, Width: w, Height: h, Data: y, UV: uv})
		}, false},
		{"WriteVideo", func(vw *VideoWriter) error { return vw.WriteVideo(straight) }, true},
	}
	path := filepath.Join(t.TempDir(), "alpha.mov")
	vw, err := CreateVideo(path, VideoConfig{Video: VideoStream{Codec: ProRes4444, Alpha: true, Width: w, Height: h, RateNum: 10}})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range frames {
		if err := f.write(vw); err != nil {
			vw.Abort()
			t.Fatalf("%s: %v", f.name, err)
		}
	}
	if err := vw.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenVideo(path, ReadConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for i, f := range frames {
		img, _, err := r.Frame(time.Duration(i) * 100 * time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		p := img.(*image.NRGBA)
		left, right := p.NRGBAAt(w/4, h/2), p.NRGBAAt(w*3/4, h/2)
		want, wantRight, tolerance := alphaFill, color.NRGBA{}, 6
		if !f.alpha {
			c := opaque.RGBAAt(w/4, h/2)
			want, wantRight = color.NRGBA{c.R, c.G, c.B, 255}, color.NRGBA{A: 255}
		}
		if f.name == "NV12" {
			// 4:2:0 chroma upsampled to ProRes's 4:4:4 moves a steep gradient's blue by up to 9.
			tolerance = 10
		}
		if !colorNear(left, want, tolerance) || right.A != wantRight.A {
			t.Errorf("%s: pixels %v and %v, want %v and alpha %d", f.name, left, right, want, wantRight.A)
		}
	}
}

func colorNear(a, b color.NRGBA, tolerance int) bool {
	for _, d := range []int{int(a.R) - int(b.R), int(a.G) - int(b.G), int(a.B) - int(b.B), int(a.A) - int(b.A)} {
		if d < -tolerance || d > tolerance {
			return false
		}
	}
	return true
}

func TestWriteFrameRefuses(t *testing.T) {
	mustLoad(t)
	const w, h = 64, 48
	for name, f := range map[string]Frame{
		"another size":               {Format: BGRA, Width: 32, Height: h, Data: make([]byte, 32*h*4)},
		"no format":                  {Width: w, Height: h, Data: make([]byte, w*h*4)},
		"an unknown format":          {Format: "yuv420p", Width: w, Height: h, Data: make([]byte, w*h*4)},
		"no pixels":                  {Format: BGRA, Width: w, Height: h},
		"rows shorter than a row":    {Format: BGRX, Width: w, Height: h, Data: make([]byte, w*h*4), Stride: w*4 - 4},
		"a short last row":           {Format: RGBA, Width: w, Height: h, Data: make([]byte, w*h*4-1)},
		"a short UV plane":           {Format: NV12, Width: w, Height: h, Data: make([]byte, w*h), UV: make([]byte, w*h/2-1)},
		"a short NV12 buffer":        {Format: NV12, Width: w, Height: h, Data: make([]byte, w*h*3/2-1)},
		"a narrow UV stride":         {Format: NV12, Width: w, Height: h, Data: make([]byte, w*h), UV: make([]byte, w*h/2), UVStride: w - 2},
		"a stride that overflows":    {Format: BGRA, Width: w, Height: h, Data: make([]byte, w*h*4), Stride: math.MaxInt/4 + 1},
		"a UV stride that overflows": {Format: NV12, Width: w, Height: h, Data: make([]byte, w*h), UV: make([]byte, w*h/2), UVStride: math.MaxInt/4 + 1},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			vw, err := CreateVideo(filepath.Join(dir, "a.mp4"), VideoConfig{Video: VideoStream{Width: w, Height: h, RateNum: 30}})
			if err != nil {
				t.Fatal(err)
			}
			if err := vw.WriteFrame(f); err == nil {
				t.Error("the frame was taken")
			}
			if err := vw.Close(); err == nil {
				t.Error("Close after a refused frame gave no error")
			}
			if left := leftovers(t, dir); len(left) != 0 {
				t.Errorf("a failed file left %v", left)
			}
		})
	}
}

func TestAlphaConversionsBitExact(t *testing.T) {
	src := make([]byte, 256*4)
	dst := make([]byte, 256*4)
	for a := range 256 {
		for c := range 256 {
			src[c*4] = byte(c)
			src[c*4+1] = byte(c)
			src[c*4+2] = byte(c)
			src[c*4+3] = byte(a)
		}
		premultiply(dst, src)
		for c := range 256 {
			want := byte(c)
			if a != 255 {
				want = byte((uint32(c)*uint32(a) + 127) / 255)
			}
			if dst[c*4] != want || dst[c*4+1] != want || dst[c*4+2] != want || dst[c*4+3] != byte(a) {
				t.Fatalf("premultiply(c=%d, a=%d) = %v, want %d", c, a, dst[c*4:c*4+4], want)
			}
		}
		unpremultiply(dst, src)
		for c := range 256 {
			var want byte
			switch a {
			case 255:
				want = byte(c)
			case 0:
				want = 0
			default:
				want = byte(min(255, (uint32(c)*255+uint32(a)/2)/uint32(a)))
			}
			if dst[c*4] != want || dst[c*4+1] != want || dst[c*4+2] != want || dst[c*4+3] != byte(a) {
				t.Fatalf("unpremultiply(c=%d, a=%d) = %v, want %d", c, a, dst[c*4:c*4+4], want)
			}
		}
	}
}

func TestRotateParity(t *testing.T) {
	dims := [][2]int{{1, 1}, {3, 5}, {32, 32}, {33, 65}, {67, 53}, {160, 90}, {333, 241}}
	for _, d := range dims {
		w, h := d[0], d[1]
		src := make([]byte, w*h*4)
		for i := range w * h {
			binary.LittleEndian.PutUint32(src[i*4:], uint32(0x11223344+i*13))
		}
		for _, deg := range []int{90, 180, 270} {
			got := make([]byte, len(src))
			want := make([]byte, len(src))
			rotate(got, src, w, h, deg)
			for y := range h {
				for x := range w {
					so := (y*w + x) * 4
					var dx, dy, dw int
					switch deg {
					case 90:
						dx, dy, dw = h-1-y, x, h
					case 180:
						dx, dy, dw = w-1-x, h-1-y, w
					case 270:
						dx, dy, dw = y, w-1-x, h
					}
					do := (dy*dw + dx) * 4
					copy(want[do:do+4], src[so:so+4])
				}
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("rotate %dx%d deg=%d mismatch", w, h, deg)
			}
		}
	}
}

func TestUnpremulTableExact(t *testing.T) {
	for a := 1; a < 255; a++ {
		entry := unpremulTable[a]
		for c := 0; c <= 255; c++ {
			want := min(255, (c*255+a/2)/a)
			got := int(min(255, (uint32(c)*entry.inv+entry.bias)>>16))
			if got != want {
				t.Fatalf("a=%d c=%d: got %d, want %d", a, c, got, want)
			}
		}
	}
	// Verify branchless premultiply and unpremultiply across all alpha values
	// including 0 and 255, non-multiple-of-4 pixel tail, and parallel large buffer.
	for _, npix := range []int{256 + 3, 160000 + 3} {
		src := make([]byte, npix*4)
		dst := make([]byte, npix*4)
		for i := range npix {
			a := byte(i % 256)
			src[i*4] = byte((i * 37) % 256)
			src[i*4+1] = byte((i * 73) % 256)
			src[i*4+2] = byte((i * 113) % 256)
			src[i*4+3] = a
		}
		premultiply(dst, src)
		for i := range npix {
			a := int(src[i*4+3])
			for ch := range 3 {
				c := int(src[i*4+ch])
				want := (c*a + 127) / 255
				if a == 255 {
					want = c
				} else if a == 0 {
					want = 0
				} else {
					v := c*a + 128
					want = (v + (v >> 8)) >> 8
				}
				if int(dst[i*4+ch]) != want {
					t.Fatalf("premultiply npix=%d pix %d ch %d (c=%d a=%d): got %d, want %d", npix, i, ch, c, a, dst[i*4+ch], want)
				}
			}
			if dst[i*4+3] != src[i*4+3] {
				t.Fatalf("premultiply npix=%d pix %d alpha: got %d, want %d", npix, i, dst[i*4+3], src[i*4+3])
			}
		}
		unpremultiply(dst, src)
		for i := range npix {
			a := int(src[i*4+3])
			for ch := range 3 {
				c := int(src[i*4+ch])
				var want int
				switch a {
				case 0:
					want = 0
				case 255:
					want = c
				default:
					want = min(255, (c*255+a/2)/a)
				}
				if int(dst[i*4+ch]) != want {
					t.Fatalf("unpremultiply npix=%d pix %d ch %d (c=%d a=%d): got %d, want %d", npix, i, ch, c, a, dst[i*4+ch], want)
				}
			}
			if dst[i*4+3] != src[i*4+3] {
				t.Fatalf("unpremultiply npix=%d pix %d alpha: got %d, want %d", npix, i, dst[i*4+3], src[i*4+3])
			}
		}
		// Verify in-place aliasing (dst == src) on parallel and scalar paths.
		inPlace := slices.Clone(src)
		unpremultiply(inPlace, inPlace)
		if !bytes.Equal(inPlace, dst) {
			t.Fatalf("in-place unpremultiply npix=%d mismatch", npix)
		}
	}
}

// BenchmarkWrite1080p compares the CPU a 1080p frame captured as BGRA with padded rows costs written with WriteFrame against swizzling it into an *image.RGBA for WriteVideo, each on the platform's first H.264 encoder. cpu-ns/op is the process's CPU time, the encoder's threads included.
func BenchmarkWrite1080p(b *testing.B) {
	if err := ffmpeg.Load(); err != nil {
		b.Fatal(err)
	}
	const w, h, stride = 1920, 1080, 1920*4 + 256
	capture := pad(gradient(w, h), stride, true, 0)
	for _, c := range []struct {
		name  string
		write func(*VideoWriter) error
	}{
		{"WriteVideo swizzled", func() func(*VideoWriter) error {
			rgba := image.NewRGBA(image.Rect(0, 0, w, h))
			return func(vw *VideoWriter) error {
				for y := range h {
					src, dst := capture[y*stride:][:w*4], rgba.Pix[y*rgba.Stride:][:w*4]
					for i := 0; i < len(dst); i += 4 {
						dst[i], dst[i+1], dst[i+2], dst[i+3] = src[i+2], src[i+1], src[i], src[i+3]
					}
				}
				return vw.WriteVideo(rgba)
			}
		}()},
		{"WriteFrame BGRA", func(vw *VideoWriter) error {
			return vw.WriteFrame(Frame{Format: BGRA, Width: w, Height: h, Data: capture, Stride: stride})
		}},
	} {
		b.Run(c.name, func(b *testing.B) {
			vw, err := CreateVideo(filepath.Join(b.TempDir(), "a.mp4"), VideoConfig{Video: VideoStream{Width: w, Height: h, RateNum: 60}})
			if err != nil {
				b.Fatal(err)
			}
			defer vw.Abort()
			b.Logf("encoder %s (hardware %v)", vw.Encoder(), vw.Hardware())
			start := processCPU()
			b.ResetTimer()
			for range b.N {
				if err := c.write(vw); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(processCPU()-start)/float64(b.N), "cpu-ns/op")
		})
	}
}
