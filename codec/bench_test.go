package codec

import (
	"math"
	"testing"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

func BenchmarkAudioOpus(b *testing.B) {
	if err := ffmpeg.Load(); err != nil {
		b.Fatal(err)
	}
	enc, err := NewAudioEncoder(AudioEncoderConfig{SampleRate: 48000, Channels: 2, BitRate: 96000})
	if err != nil {
		b.Fatal(err)
	}
	defer enc.Close()
	dec, err := NewAudioDecoder(AudioDecoderConfig{SampleRate: 48000, Channels: 2})
	if err != nil {
		b.Fatal(err)
	}
	defer dec.Close()

	n := enc.FrameSize() * enc.Channels()
	f32 := make([]float32, n)
	i16 := make([]int16, n)
	for i := range enc.FrameSize() {
		v := float32(0.5 * math.Sin(2*math.Pi*440*float64(i)/48000))
		f32[2*i] = v
		f32[2*i+1] = -v
		i16[2*i] = int16(v * 32767)
		i16[2*i+1] = int16(-v * 32767)
	}
	pkts, err := enc.Encode(f32)
	if err != nil || len(pkts) == 0 {
		b.Fatalf("warmup encode: %v (%d pkts)", err, len(pkts))
	}
	pkt := pkts[0].Data

	b.Run("EncodeFloat32", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := enc.Encode(f32); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("EncodeInt16", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := enc.EncodeInt16(i16); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("DecodeFloat32", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := dec.Decode(pkt); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("DecodeInt16", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := dec.DecodeInt16(pkt); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestToInt16Parity(t *testing.T) {
	ref := func(s float32) int16 {
		if s >= 1 {
			return 32767
		}
		if s <= -1 {
			return -32767
		}
		v := float64(s) * 32767
		if v >= 0 {
			return int16(v + 0.5)
		}
		if v < 0 {
			return int16(v - 0.5)
		}
		return 0
	}
	cases := []float32{
		0, float32(math.Copysign(0, -1)), 1, -1, 1.5, -1.5,
		float32(math.Inf(1)), float32(math.Inf(-1)), float32(math.NaN()),
		0.5 / 32767, -0.5 / 32767, 1.5 / 32767, -1.5 / 32767,
		0.99999, -0.99999, 1e-7, -1e-7,
	}
	for i := -1000; i <= 1000; i++ {
		cases = append(cases, float32(i)/997.0)
	}
	for _, s := range cases {
		if got, want := toInt16(s), ref(s); got != want {
			t.Fatalf("toInt16(%g) = %d, want %d", s, got, want)
		}
	}
}

func BenchmarkToInt16(b *testing.B) {
	in := make([]float32, 4800)
	for i := range in {
		in[i] = float32(math.Sin(float64(i)*0.1)) * 1.1
	}
	out := make([]int16, len(in))
	b.ReportAllocs()
	for b.Loop() {
		for i, s := range in {
			out[i] = toInt16(s)
		}
	}
}

func BenchmarkCopyNV12Planes(b *testing.B) {
	if err := ffmpeg.Load(); err != nil {
		b.Fatal(err)
	}
	const w, h = 1920, 1080
	f := ffmpeg.NewFrame()
	if f == nil {
		b.Fatal("NewFrame failed")
	}
	defer f.Free()
	if err := f.AllocBuffer(w, h, ffmpeg.PixelFormat("nv12")); err != nil {
		b.Fatal(err)
	}
	yBuf := make([]byte, w*h)
	uvBuf := make([]byte, w*(h/2))

	b.Run("copyOut_1080p", func(b *testing.B) {
		b.SetBytes(int64(len(yBuf) + len(uvBuf)))
		b.ReportAllocs()
		for b.Loop() {
			if err := copyOut(yBuf, w, f, 0, w, h); err != nil {
				b.Fatal(err)
			}
			if err := copyOut(uvBuf, w, f, 1, w, h/2); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("copyPlane_1080p", func(b *testing.B) {
		b.SetBytes(int64(len(yBuf) + len(uvBuf)))
		b.ReportAllocs()
		for b.Loop() {
			copyPlane(f, 0, yBuf, w, w, h)
			copyPlane(f, 1, uvBuf, w, w, h/2)
		}
	})
}
