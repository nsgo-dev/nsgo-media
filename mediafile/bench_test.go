package mediafile

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

func BenchmarkAlphaConversions(b *testing.B) {
	const w, h = 1920, 1080
	src := make([]byte, w*h*4)
	dst := make([]byte, w*h*4)
	for i := 0; i < len(src); i += 4 {
		// Mix of opaque (50%), transparent (10%), and translucent (40%) pixels.
		p := (i / 4) % 10
		var a byte
		switch {
		case p < 5:
			a = 255
		case p == 5:
			a = 0
		default:
			a = byte(32 + p*22)
		}
		src[i] = byte((i * 7) % (int(a) + 1))
		src[i+1] = byte((i * 13) % (int(a) + 1))
		src[i+2] = byte((i * 29) % (int(a) + 1))
		src[i+3] = a
	}

	b.Run("premultiply_1080p", func(b *testing.B) {
		b.SetBytes(int64(len(src)))
		b.ReportAllocs()
		for b.Loop() {
			premultiply(dst, src)
		}
	})
	b.Run("unpremultiply_1080p", func(b *testing.B) {
		b.SetBytes(int64(len(src)))
		b.ReportAllocs()
		for b.Loop() {
			unpremultiply(dst, src)
		}
	})
}

func BenchmarkRotate1080p(b *testing.B) {
	const w, h = 1920, 1080
	src := make([]byte, w*h*4)
	dst := make([]byte, w*h*4)
	for _, deg := range []int{90, 180, 270} {
		name := "deg90"
		if deg == 180 {
			name = "deg180"
		} else if deg == 270 {
			name = "deg270"
		}
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(src)))
			b.ReportAllocs()
			for b.Loop() {
				rotate(dst, src, w, h, deg)
			}
		})
	}
}

func BenchmarkWriteFrameNV12_1080p(b *testing.B) {
	if err := ffmpeg.Load(); err != nil {
		b.Fatal(err)
	}
	const w, h = 1920, 1080
	y := make([]byte, w*h)
	uv := make([]byte, w*(h/2))
	for i := range y {
		y[i] = byte(16 + (i % 219))
	}
	for i := range uv {
		uv[i] = 128
	}
	vw, err := CreateVideo(filepath.Join(b.TempDir(), "a.mp4"), VideoConfig{Video: VideoStream{Width: w, Height: h, RateNum: 60}})
	if err != nil {
		b.Fatal(err)
	}
	defer vw.Abort()
	f := Frame{Format: NV12, Width: w, Height: h, Data: y, Stride: w, UV: uv, UVStride: w}
	b.ReportAllocs()
	for b.Loop() {
		if err := vw.WriteFrame(f); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkVideoReaderFrame1080p(b *testing.B) {
	if err := ffmpeg.Load(); err != nil {
		b.Fatal(err)
	}
	const w, h = 1920, 1080
	path := filepath.Join(b.TempDir(), "clip.mp4")
	vw, err := CreateVideo(path, VideoConfig{Video: VideoStream{Width: w, Height: h, RateNum: 30}})
	if err != nil {
		b.Fatal(err)
	}
	y := make([]byte, w*h)
	uv := make([]byte, w*(h/2))
	for i := range 10 {
		for j := range y {
			y[j] = byte(16 + (i*17+j)%219)
		}
		if err := vw.WriteFrame(Frame{Format: NV12, Width: w, Height: h, Data: y, Stride: w, UV: uv, UVStride: w}); err != nil {
			vw.Abort()
			b.Fatal(err)
		}
	}
	if err := vw.Close(); err != nil {
		b.Fatal(err)
	}

	r, err := OpenVideo(path, ReadConfig{})
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()

	b.Run("Next_1080p", func(b *testing.B) {
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			t := time.Duration(i%10) * time.Second / 30
			if _, _, err := r.Frame(t); err != nil {
				b.Fatal(err)
			}
			i++
		}
	})
}

func BenchmarkDecodeAudio(b *testing.B) {
	if err := ffmpeg.Load(); err != nil {
		b.Fatal(err)
	}
	path := filepath.Join("..", "testdata", "av.mkv")
	b.ReportAllocs()
	for b.Loop() {
		samples, err := DecodeAudio(path, 48000, 2)
		if err != nil {
			b.Fatal(err)
		}
		if len(samples) == 0 {
			b.Fatal("empty audio")
		}
	}
}

func BenchmarkWriteAudioChunk(b *testing.B) {
	if err := ffmpeg.Load(); err != nil {
		b.Fatal(err)
	}
	// 1 second of 48 kHz stereo audio per WriteAudio call.
	samples := make([]float32, 48000*2)
	for i := range samples {
		samples[i] = float32(i%100) * 0.005
	}
	aw, err := CreateAudio(filepath.Join(b.TempDir(), "out.m4a"), AudioConfig{SampleRate: 48000, Channels: 2})
	if err != nil {
		b.Fatal(err)
	}
	defer aw.Abort()
	b.SetBytes(int64(len(samples) * 4))
	b.ReportAllocs()
	for b.Loop() {
		if err := aw.WriteAudio(samples); err != nil {
			b.Fatal(err)
		}
	}
}
