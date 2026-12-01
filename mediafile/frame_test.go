package mediafile

import (
	"image"
	"image/color"
	"math"
	"path/filepath"
	"testing"
	"time"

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

// writeOne writes one frame to an H.264 MP4 and returns what probe reads back.
func writeOne(t *testing.T, w, h int, write func(*VideoWriter) error) written {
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
	if err := vw.Close(); err != nil {
		t.Fatal(err)
	}
	return probe(t, path)
}

// difference is the mean and largest difference between two RGBA pictures' bytes.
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

// TestWriteFrameMatchesWriteVideo writes the same picture as each pixel format in rows padded as capture APIs give them, and as the *image.RGBA a caller swizzles into for WriteVideo, and finds each decoded within the encoder's and decoder's tolerance of the other.
func TestWriteFrameMatchesWriteVideo(t *testing.T) {
	mustLoad(t)
	const w, h, stride = 320, 240, 320*4 + 64
	img := gradient(w, h)
	want := writeOne(t, w, h, func(vw *VideoWriter) error {
		t.Logf("encoder %s (hardware %v)", vw.Encoder(), vw.Hardware())
		return vw.WriteVideo(img)
	})
	y, uv := nv12(img, w+32)
	contiguous := append(append([]byte(nil), y...), uv...)
	for _, c := range []struct {
		name string
		f    Frame
		// mean and most are the largest mean and single difference taken: the same bytes reach swscale but for NV12, which the test converts itself.
		mean float64
		most int
	}{
		{"BGRA", Frame{Format: BGRA, Width: w, Height: h, Data: pad(img, stride, true, 0), Stride: stride}, 0.5, 6},
		{"BGRX with junk in X", Frame{Format: BGRX, Width: w, Height: h, Data: pad(img, stride, true, 0x11), Stride: stride}, 0.5, 6},
		{"RGBA", Frame{Format: RGBA, Width: w, Height: h, Data: pad(img, stride, false, 0), Stride: stride}, 0.5, 6},
		{"BGRA without padding", Frame{Format: BGRA, Width: w, Height: h, Data: pad(img, w*4, true, 0)}, 0.5, 6},
		{"NV12 in two planes", Frame{Format: NV12, Width: w, Height: h, Data: y, Stride: w + 32, UV: uv}, 1.5, 12},
		{"NV12 in one buffer", Frame{Format: NV12, Width: w, Height: h, Data: contiguous, Stride: w + 32}, 1.5, 12},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := writeOne(t, w, h, func(vw *VideoWriter) error { return vw.WriteFrame(c.f) })
			mean, most := difference(got.first, want.first)
			t.Logf("mean difference %.3f, largest %d", mean, most)
			if mean > c.mean || most > c.most {
				t.Errorf("decoded %.3f apart on average and %d at most from WriteVideo's picture, want at most %v and %d", mean, most, c.mean, c.most)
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
