package codec

import (
	"math/rand/v2"
	"testing"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// eachEncoder runs f with a new 640×360 encoder of every backend that opens
// on this machine, and skips when none does.
func eachEncoder(t *testing.T, bitRate int, f func(*testing.T, *Encoder)) {
	t.Helper()
	if err := ffmpeg.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	opened := 0
	for _, c := range codecs {
		for _, spec := range platformEncoders(c) {
			enc, err := NewEncoder(EncoderConfig{
				Codec: c, Name: spec.name, SoftwareOnly: !spec.hardware,
				Width: 640, Height: 360, FPS: 60, BitRate: bitRate,
			})
			if err != nil {
				t.Logf("%s (hw=%v) does not open: %v", spec.name, spec.hardware, err)
				continue
			}
			if enc.Hardware() != spec.hardware {
				t.Logf("%s (hw=%v) does not open", spec.name, spec.hardware)
				enc.Close()
				continue
			}
			opened++
			name := spec.name + "_sw"
			if spec.hardware {
				name = spec.name + "_hw"
			}
			t.Run(name, func(t *testing.T) {
				defer enc.Close()
				f(t, enc)
			})
		}
	}
	if opened == 0 {
		t.Skip("no encoder opens on this machine")
	}
}

// noiseFrames are n NV12 pictures of random noise: strong enough to fill
// 8 Mbps, and mild enough for every encoder to reach 500 kbps.
func noiseFrames(w, h, n int) []Frame {
	r := rand.New(rand.NewPCG(1, 2))
	frames := make([]Frame, n)
	for i := range frames {
		data := make([]byte, w*h*3/2)
		for j := range data {
			data[j] = byte(112 + r.IntN(40))
		}
		frames[i] = Frame{Format: NV12, Width: w, Height: h, Data: data}
	}
	return frames
}

// TestSetBitRateTakesEffect lowers the bit rate of every backend between
// frames of noise: its units shrink, and the stream decodes across the change.
func TestSetBitRateTakesEffect(t *testing.T) {
	const n = 60 // frames at each rate, of which the last third is measured
	frames := noiseFrames(640, 360, 8)
	eachEncoder(t, 8_000_000, func(t *testing.T, enc *Encoder) {
		var units []AccessUnit
		for i := range 2 * n {
			if i == n {
				if err := enc.SetBitRate(500_000); err != nil {
					t.Fatalf("SetBitRate: %v", err)
				}
			}
			au, err := enc.Encode(frames[i%len(frames)], i == 0)
			if err != nil {
				t.Fatalf("frame %d Encode: %v", i, err)
			}
			if len(au.Data) == 0 {
				continue
			}
			if len(units) > 0 && au.PTS <= units[len(units)-1].PTS {
				t.Fatalf("PTS %d after %d", au.PTS, units[len(units)-1].PTS)
			}
			if au.PTS == n && enc.spec.reopenOnBitRate && !au.Keyframe {
				t.Error("the first frame of the reopened encoder is not a keyframe")
			}
			units = append(units, au)
		}

		// mean is the mean unit of the last third before PTS end, and how
		// many there are: rate control may drop frames of noise.
		mean := func(end int64) (size, count int) {
			for _, au := range units {
				if au.PTS >= end-n/3 && au.PTS < end {
					size += len(au.Data)
					count++
				}
			}
			return size / max(count, 1), count
		}
		high, highCount := mean(n)
		low, lowCount := mean(2 * n)
		t.Logf("mean unit %d bytes (%d units) at 8 Mbps, %d bytes (%d units) at 500 kbps", high, highCount, low, lowCount)
		if highCount == 0 || lowCount == 0 {
			t.Fatal("no units to compare")
		}
		if low*2 > high {
			t.Errorf("units of %d bytes at 500 kbps are not clearly smaller than %d at 8 Mbps", low, high)
		}

		dec, err := NewDecoder(DecoderConfig{Codec: enc.spec.codec})
		if err != nil {
			t.Logf("not decoded: %v", err)
			return
		}
		defer dec.Close()
		pictures := 0
		for _, au := range units {
			f, err := dec.DecodeNV12(au.Data)
			if err != nil {
				t.Fatalf("PTS %d DecodeNV12: %v", au.PTS, err)
			}
			if f != nil {
				pictures++
			}
		}
		if pictures < len(units)-1 {
			t.Errorf("decoded %d pictures of %d units (hw=%v)", pictures, len(units), dec.Hardware())
		}
	})
}

// TestSetBitRateReopensOnce checks that only a rate differing from the
// running one at the next frame reopens a backend that needs it, once.
func TestSetBitRateReopensOnce(t *testing.T) {
	const rate = 4_000_000
	frame := noiseFrames(640, 360, 1)[0]
	eachEncoder(t, rate, func(t *testing.T, enc *Encoder) {
		encode := func() (reopened bool) {
			t.Helper()
			before := enc.enc
			if _, err := enc.Encode(frame, false); err != nil {
				t.Fatalf("Encode: %v", err)
			}
			return enc.enc != before
		}
		encode()
		for _, tc := range []struct {
			name   string
			rates  []int
			reopen bool
		}{
			{"the unchanged rate", []int{rate}, false},
			{"a rate set and taken back", []int{rate / 2, rate}, false},
			{"several rates", []int{rate / 2, rate / 3, rate / 4}, enc.spec.reopenOnBitRate},
			{"the rate it reopened at", []int{rate / 4}, false},
		} {
			for _, bps := range tc.rates {
				if err := enc.SetBitRate(bps); err != nil {
					t.Fatalf("SetBitRate(%d): %v", bps, err)
				}
			}
			if got := encode(); got != tc.reopen {
				t.Errorf("%s: reopened %v, want %v", tc.name, got, tc.reopen)
			}
			if encode() {
				t.Errorf("%s: reopened again on the frame after", tc.name)
			}
		}
	})
}

// TestSetBitRateKeepsFrames changes the bit rate twice in a stream easy
// enough for rate control to drop nothing: every frame comes out, in order,
// from backends that delay frames too.
func TestSetBitRateKeepsFrames(t *testing.T) {
	const n = 24
	data := make([]byte, 640*360*3/2)
	for i := range data {
		data[i] = 128
	}
	frame := Frame{Format: NV12, Width: 640, Height: 360, Data: data}
	eachEncoder(t, 8_000_000, func(t *testing.T, enc *Encoder) {
		next := int64(0)
		// Frames past n push out the ones the encoder delays.
		for i := 0; i < n+32 && next < n; i++ {
			switch i {
			case n / 3:
				enc.SetBitRate(6_000_000)
			case n/3 + 2: // while units of the first encoder may still be held
				enc.SetBitRate(4_000_000)
			}
			au, err := enc.Encode(frame, i == 0)
			if err != nil {
				t.Fatalf("frame %d Encode: %v", i, err)
			}
			if len(au.Data) == 0 {
				continue
			}
			if au.PTS != next {
				t.Fatalf("frame %d gave PTS %d, want %d", i, au.PTS, next)
			}
			next++
		}
		if next < n {
			t.Errorf("got %d of %d frames", next, n)
		}
	})
}

// TestEncodersKeepColor encodes BGRA patches with fewer than the 720 rows from
// which a decoder takes a stream that names no matrix for BT.709: every
// backend's pictures must come with the matrix they were made with, BT.601
// for VP8 and BT.709 for the others, and the colors come back.
func TestEncodersKeepColor(t *testing.T) {
	const w, h = 640, 360
	patches := [][3]byte{{200, 30, 30}, {30, 200, 30}, {30, 30, 200}, {200, 200, 30}, {30, 200, 200}, {200, 30, 200}, {128, 128, 128}, {230, 230, 230}}
	patch := w / len(patches)
	data := make([]byte, w*h*4)
	for i := 0; i < len(data); i += 4 {
		p := patches[i/4%w/patch]
		data[i], data[i+1], data[i+2], data[i+3] = p[2], p[1], p[0], 0xff
	}
	eachEncoder(t, 8_000_000, func(t *testing.T, enc *Encoder) {
		// Two decoders, as a picture goes to only one format.
		rgba, err := NewDecoder(DecoderConfig{Codec: enc.spec.codec})
		if err != nil {
			t.Skip(err)
		}
		defer rgba.Close()
		yuv := newDecoder(t, DecoderConfig{Codec: enc.spec.codec})
		for i := range 32 { // for the encoders that delay frames
			au, err := enc.Encode(Frame{Format: BGRA, Width: w, Height: h, Data: data}, i == 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(au.Data) == 0 {
				continue
			}
			img, err := rgba.Decode(au.Data)
			if err != nil {
				t.Fatal(err)
			}
			f, err := yuv.DecodeNV12(au.Data)
			if err != nil {
				t.Fatal(err)
			}
			if img == nil || f == nil {
				continue
			}
			if want := ColorMatrix(colorSpace(enc.spec.codec)); f.Color.Matrix != want || f.Color.Range != RangeLimited {
				t.Errorf("the picture has %+v, want matrix %d in limited range", f.Color, want)
			}
			for j, p := range patches {
				got := img.Pix[h/2*img.Stride+(j*patch+patch/2)*4:]
				for k := range p {
					if d := int(got[k]) - int(p[k]); d > 8 || d < -8 {
						t.Errorf("patch %v came out %v", p, got[:3])
						break
					}
				}
			}
			return
		}
		t.Error("no picture came out")
	})
}
