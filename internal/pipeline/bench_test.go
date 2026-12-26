package pipeline

import (
	"crypto/aes"
	"crypto/cipher"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/audioout"
	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

func BenchmarkPacketQueuePutGet(b *testing.B) {
	q := newPacketQueue(ffmpeg.Rational{Num: 1, Den: 90000}, nil)
	defer q.close()
	// Pre-fill 16 items so the queue operates at steady depth like demux/decode.
	for range 16 {
		q.put(item{gen: 1})
	}
	b.ReportAllocs()
	for b.Loop() {
		q.put(item{gen: 1})
		if _, ok := q.get(); !ok {
			b.Fatal("closed")
		}
	}
}

func BenchmarkAudioRingFill(b *testing.B) {
	const framesPerChunk = 1024
	const ch = 2
	samples := make([]float32, framesPerChunk*ch)
	for i := range samples {
		samples[i] = float32(i%100) * 0.005
	}
	dst := make([]float32, framesPerChunk*ch)
	perFrame := float64(time.Second) / 48000

	for _, tc := range []struct {
		name string
		vol  float64
	}{
		{"UnityGain", 1.0},
		{"ScaledGain", 0.5},
		{"MutedGain", 0.0},
	} {
		b.Run(tc.name, func(b *testing.B) {
			r := newAudioRing(1)
			r.setFormat(48000, ch)
			r.setVolume(tc.vol)
			r.start(0)
			var pts time.Duration
			for range 4 {
				r.push(1, chunk{samples: samples, pts: pts, perFrame: perFrame})
				pts += time.Duration(float64(framesPerChunk) * perFrame)
			}
			b.SetBytes(int64(len(dst) * 4))
			b.ReportAllocs()
			for b.Loop() {
				r.push(1, chunk{samples: samples, pts: pts, perFrame: perFrame})
				r.fill(dst)
				_ = r.position(r.written)
				pts += time.Duration(float64(framesPerChunk) * perFrame)
			}
		})
	}
}

func BenchmarkAudioRingFillIECSilent(b *testing.B) {
	r := newAudioRing(1)
	iec := audioout.IEC{Codec: "ac3", SampleRate: 48000, Channels: 6}
	r.reset(iec.CarrierRate(), iec.CarrierChannels(), &iec)
	r.setMuted(true)
	r.start(0)
	burst := make([]byte, 6144)
	dst := make([]byte, 6144)
	perFrame := float64(time.Second) / float64(iec.CarrierRate())
	var pts time.Duration
	b.SetBytes(int64(len(dst)))
	b.ReportAllocs()
	for b.Loop() {
		r.push(1, chunk{data: burst, pts: pts, perFrame: perFrame})
		r.fillIEC(dst)
		_ = r.position(r.written)
		pts += 32 * time.Millisecond
	}
}

func BenchmarkRotate1080p(b *testing.B) {
	const w, h = 1920, 1080
	src := make([]byte, w*h*4)
	dst := make([]byte, w*h*4)
	for _, tc := range []struct {
		name string
		deg  int
	}{{"deg90", 90}, {"deg180", 180}, {"deg270", 270}} {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(src)))
			b.ReportAllocs()
			for b.Loop() {
				rotate(dst, src, w, h, tc.deg)
			}
		})
	}
}

func BenchmarkCueStoreAt(b *testing.B) {
	var cs cueStore
	cues := make([]Cue, 2000)
	for i := range cues {
		start := time.Duration(i*3) * time.Second
		cues[i] = Cue{Start: start, End: start + 2500*time.Millisecond, Text: "subtitle line"}
	}
	cs.set(0, cues)
	// Query near the end of a 2-hour movie (60 Hz tick path).
	queryTime := time.Duration(1850*3)*time.Second + time.Second
	b.ReportAllocs()
	for b.Loop() {
		got := cs.at(0, queryTime, 0)
		if len(got) != 1 {
			b.Fatalf("got %d cues", len(got))
		}
	}
}

func BenchmarkPlainSubtitles(b *testing.B) {
	b.Run("plainASS", func(b *testing.B) {
		in := `{\an8\pos(640,50)}Hello\NWorld\hwith {\i1}override{\i0} tags`
		b.ReportAllocs()
		for b.Loop() {
			_ = plainASS(in)
		}
	})
	b.Run("plainMarkup", func(b *testing.B) {
		in := `<i>Hello</i> &amp; <b>World</b> &lt;test&gt; &nbsp; line`
		b.ReportAllocs()
		for b.Loop() {
			_ = plainMarkup(in)
		}
	})
}

func BenchmarkDecryptSourceRead(b *testing.B) {
	key := make([]byte, 16)
	iv := make([]byte, 16)
	for i := range key {
		key[i] = byte(i + 1)
		iv[i] = byte(16 - i)
	}
	// 256 KiB plaintext + 16 bytes PKCS#7 padding.
	const plainLen = 256 << 10
	plain := make([]byte, plainLen+aes.BlockSize)
	for i := range plainLen {
		plain[i] = byte(i)
	}
	for i := plainLen; i < len(plain); i++ {
		plain[i] = aes.BlockSize
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		b.Fatal(err)
	}
	ct := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, plain)

	out := make([]byte, 32<<10)
	b.SetBytes(int64(plainLen))
	b.ReportAllocs()
	for b.Loop() {
		seg := &segmentSource{buf: ct, err: io.EOF}
		seg.cond = sync.NewCond(&seg.mu)
		ds, err := newDecryptSource(seg, key, iv)
		if err != nil {
			b.Fatal(err)
		}
		total := 0
		for {
			n, err := ds.Read(out)
			total += n
			if err == io.EOF {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
		}
		if total != plainLen {
			b.Fatalf("read %d bytes, want %d", total, plainLen)
		}
	}
}
