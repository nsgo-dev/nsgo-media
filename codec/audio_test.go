package codec_test

import (
	"math"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-media/codec"
)

// sine returns n samples a channel of interleaved sines, one frequency for
// each channel, at amplitude 0.5.
func sine(rate, n int, freqs ...float64) []float32 {
	ch := len(freqs)
	out := make([]float32, n*ch)
	for i := range n {
		for c, f := range freqs {
			out[i*ch+c] = float32(0.5 * math.Sin(2*math.Pi*f*float64(i)/float64(rate)))
		}
	}
	return out
}

// channel returns channel c of interleaved samples.
func channel(pcm []float32, ch, c int) []float64 {
	out := make([]float64, len(pcm)/ch)
	for i := range out {
		out[i] = float64(pcm[i*ch+c])
	}
	return out
}

func rms(x []float64) float64 {
	var sum float64
	for _, v := range x {
		sum += v * v
	}
	return math.Sqrt(sum / float64(len(x)))
}

// power is x's power at freq through the Goertzel algorithm.
func power(x []float64, rate int, freq float64) float64 {
	k := 2 * math.Cos(2*math.Pi*freq/float64(rate))
	var s1, s2 float64
	for _, v := range x {
		s1, s2 = v+k*s1-s2, s1
	}
	return (s1*s1 + s2*s2 - k*s1*s2) / float64(len(x)*len(x))
}

// peak is the frequency in steps of 5 Hz from 100 to 4000 Hz where x has
// the most power.
func peak(x []float64, rate int) float64 {
	best, bestPower := 0.0, -1.0
	for f := 100.0; f <= 4000; f += 5 {
		if p := power(x, rate, f); p > bestPower {
			best, bestPower = f, p
		}
	}
	return best
}

func newOpusPair(t *testing.T, enc codec.AudioEncoderConfig, dec codec.AudioDecoderConfig) (*codec.AudioEncoder, *codec.AudioDecoder) {
	t.Helper()
	e, err := codec.NewAudioEncoder(enc)
	if err != nil {
		t.Fatalf("NewAudioEncoder: %v", err)
	}
	t.Cleanup(func() { e.Close() })
	d, err := codec.NewAudioDecoder(dec)
	if err != nil {
		t.Fatalf("NewAudioDecoder: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return e, d
}

// TestOpusRoundTrip encodes a second of stereo sines at 48 kHz, frame by
// frame, and checks each frame gives one packet at once and the decoded
// sound keeps each channel's frequency and energy.
func TestOpusRoundTrip(t *testing.T) {
	e, d := newOpusPair(t, codec.AudioEncoderConfig{BitRate: 96000}, codec.AudioDecoderConfig{})
	if e.SampleRate() != 48000 || e.Channels() != 2 || e.FrameDuration() != 10*time.Millisecond || e.BitRate() != 96000 {
		t.Fatalf("encoder = %d Hz, %d channels, %v, %d bps; want 48000 Hz, 2 channels, 10ms, 96000 bps",
			e.SampleRate(), e.Channels(), e.FrameDuration(), e.BitRate())
	}
	if d.SampleRate() != 48000 || d.Channels() != 2 {
		t.Fatalf("decoder = %d Hz, %d channels; want 48000 Hz, 2 channels", d.SampleRate(), d.Channels())
	}
	if e.FrameSize() != 480 {
		t.Fatalf("FrameSize = %d, want 480", e.FrameSize())
	}
	const n = 48000
	in := sine(48000, n, 440, 1000)
	var out []float32
	var bytes int
	for i := 0; i < n; i += e.FrameSize() {
		pkts, err := e.Encode(in[i*2 : (i+e.FrameSize())*2])
		if err != nil {
			t.Fatalf("Encode frame %d: %v", i/e.FrameSize(), err)
		}
		if len(pkts) != 1 {
			t.Fatalf("frame %d gave %d packets, want 1", i/e.FrameSize(), len(pkts))
		}
		p := pkts[0]
		if p.PTS != int64(i) || p.Samples != e.FrameSize() || len(p.Data) == 0 {
			t.Fatalf("frame %d: PTS %d, %d samples, %d bytes; want PTS %d, %d samples", i/e.FrameSize(), p.PTS, p.Samples, len(p.Data), i, e.FrameSize())
		}
		bytes += len(p.Data)
		pcm, err := d.Decode(p.Data)
		if err != nil {
			t.Fatalf("Decode frame %d: %v", i/e.FrameSize(), err)
		}
		if len(pcm) != e.FrameSize()*2 {
			t.Fatalf("frame %d decoded to %d samples, want %d", i/e.FrameSize(), len(pcm), e.FrameSize()*2)
		}
		out = append(out, pcm...)
	}
	if kbps := float64(bytes) * 8 / 1000; kbps < 72 || kbps > 120 {
		t.Errorf("a second took %.1f kbit at 96 kbps", kbps)
	}
	// Skip the first 100 ms, where the decoder's output starts.
	for c, want := range []float64{440, 1000} {
		got := channel(out, 2, c)[4800:]
		ref := channel(in, 2, c)[4800:]
		if f := peak(got, 48000); math.Abs(f-want) > 5 {
			t.Errorf("channel %d peaks at %.0f Hz, want %.0f", c, f, want)
		}
		if ratio := rms(got) / rms(ref); ratio < 0.8 || ratio > 1.2 {
			t.Errorf("channel %d keeps %.2f of its RMS", c, ratio)
		}
		other := []float64{1000, 440}[c]
		if leak := power(got, 48000, other) / power(got, 48000, want); leak > 0.01 {
			t.Errorf("channel %d carries %.3f of the other channel's tone", c, leak)
		}
	}
}

// TestOpusLatency checks the delay from a sample going in to it coming out
// of the decoder is within libopus' low-delay lookahead.
func TestOpusLatency(t *testing.T) {
	e, d := newOpusPair(t, codec.AudioEncoderConfig{Channels: 1, BitRate: 64000}, codec.AudioDecoderConfig{Channels: 1})
	// Noise from a linear congruential generator, smoothed to keep it in
	// Opus' band.
	const n = 48000
	in := make([]float32, n)
	seed, prev := uint32(1), float32(0)
	for i := range in {
		seed = seed*1664525 + 1013904223
		v := float32(int32(seed)) / math.MaxInt32 * 0.4
		prev = (prev + v) / 2
		in[i] = prev
	}
	var out []float32
	for i := 0; i < n; i += e.FrameSize() {
		pkts, err := e.Encode(in[i : i+e.FrameSize()])
		if err != nil || len(pkts) != 1 {
			t.Fatalf("Encode frame %d: %d packets, %v", i/e.FrameSize(), len(pkts), err)
		}
		pcm, err := d.Decode(pkts[0].Data)
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		out = append(out, pcm...)
	}
	best, bestCorr := 0, -1.0
	for lag := range 960 {
		var xy, xx, yy float64
		for i := 4800; i < n-960; i++ {
			x, y := float64(in[i]), float64(out[i+lag])
			xy += x * y
			xx += x * x
			yy += y * y
		}
		if c := xy / math.Sqrt(xx*yy); c > bestCorr {
			best, bestCorr = lag, c
		}
	}
	t.Logf("delay %d samples (%.2f ms), correlation %.3f", best, float64(best)/48, bestCorr)
	if bestCorr < 0.75 {
		t.Errorf("decoded noise correlates %.3f with its input", bestCorr)
	}
	if best > 240 {
		t.Errorf("delay %d samples is over 5 ms", best)
	}
}

// TestOpusFrameDurations checks each frame duration's frame size, at 48 kHz
// stereo and 16 kHz mono.
func TestOpusFrameDurations(t *testing.T) {
	for _, rate := range []int{48000, 16000} {
		ch := 2
		if rate != 48000 {
			ch = 1
		}
		for _, dur := range []time.Duration{2500 * time.Microsecond, 5 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, 60 * time.Millisecond} {
			e, d := newOpusPair(t,
				codec.AudioEncoderConfig{SampleRate: rate, Channels: ch, FrameDuration: dur},
				codec.AudioDecoderConfig{SampleRate: rate, Channels: ch})
			want := int(int64(rate) * int64(dur) / int64(time.Second))
			if e.FrameSize() != want {
				t.Errorf("%d Hz, %v: FrameSize %d, want %d", rate, dur, e.FrameSize(), want)
				continue
			}
			freqs := []float64{440, 660}[:ch]
			pcm := sine(rate, want*4, freqs...)
			pkts, err := e.Encode(pcm)
			if err != nil || len(pkts) != 4 {
				t.Errorf("%d Hz, %v: Encode gave %d packets, %v; want 4", rate, dur, len(pkts), err)
				continue
			}
			var got int
			for _, p := range pkts {
				out, err := d.Decode(p.Data)
				if err != nil {
					t.Fatalf("%d Hz, %v: Decode: %v", rate, dur, err)
				}
				got += len(out)
			}
			// Resampling from Opus' 48 kHz may hold a few samples back.
			if got > len(pcm) || got < len(pcm)-64*ch {
				t.Errorf("%d Hz, %v: decoded %d samples, want about %d", rate, dur, got, len(pcm))
			}
		}
	}
}

// TestOpusBuffering feeds samples in pieces that are no whole frames and
// checks the packets follow each other and Flush encodes the rest.
func TestOpusBuffering(t *testing.T) {
	e, d := newOpusPair(t, codec.AudioEncoderConfig{FrameDuration: 20 * time.Millisecond}, codec.AudioDecoderConfig{})
	if pkts, err := e.Flush(); err != nil || pkts != nil {
		t.Fatalf("Flush with nothing waiting = %d packets, %v", len(pkts), err)
	}
	const n = 10000
	in := sine(48000, n, 300, 500)
	var pkts []codec.AudioPacket
	for i := 0; i < n; i += 137 {
		got, err := e.Encode(in[i*2 : min(i+137, n)*2])
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		pkts = append(pkts, got...)
	}
	if want := n / e.FrameSize(); len(pkts) != want {
		t.Fatalf("%d samples gave %d packets, want %d", n, len(pkts), want)
	}
	rest, err := e.Flush()
	if err != nil || len(rest) != 1 {
		t.Fatalf("Flush = %d packets, %v; want 1", len(rest), err)
	}
	pkts = append(pkts, rest...)
	for i, p := range pkts {
		if p.PTS != int64(i*e.FrameSize()) {
			t.Errorf("packet %d PTS %d, want %d", i, p.PTS, i*e.FrameSize())
		}
		out, err := d.Decode(p.Data)
		if err != nil || len(out) != e.FrameSize()*2 {
			t.Fatalf("packet %d decoded to %d samples, %v", i, len(out), err)
		}
	}
	if pkts, err := e.Flush(); err != nil || pkts != nil {
		t.Errorf("second Flush = %d packets, %v", len(pkts), err)
	}
}

// TestOpusInt16 round-trips 16-bit samples.
func TestOpusInt16(t *testing.T) {
	e, d := newOpusPair(t, codec.AudioEncoderConfig{}, codec.AudioDecoderConfig{})
	const n = 24000
	in := make([]int16, n*2)
	for i, s := range sine(48000, n, 440, 440) {
		in[i] = int16(s * 32767)
	}
	pkts, err := e.EncodeInt16(in)
	if err != nil || len(pkts) != n/e.FrameSize() {
		t.Fatalf("EncodeInt16 = %d packets, %v", len(pkts), err)
	}
	var out []int16
	for _, p := range pkts {
		pcm, err := d.DecodeInt16(p.Data)
		if err != nil {
			t.Fatalf("DecodeInt16: %v", err)
		}
		out = append(out, pcm...)
	}
	if len(out) != len(in) {
		t.Fatalf("decoded %d samples, want %d", len(out), len(in))
	}
	var sumIn, sumOut float64
	for i := 4800 * 2; i < len(in); i++ {
		sumIn += float64(in[i]) * float64(in[i])
		sumOut += float64(out[i]) * float64(out[i])
	}
	if ratio := math.Sqrt(sumOut / sumIn); ratio < 0.8 || ratio > 1.2 {
		t.Errorf("16-bit round trip keeps %.2f of the RMS", ratio)
	}
}

// TestOpusSetBitRate checks a new bit rate changes the packets' size and
// the decoder follows it.
func TestOpusSetBitRate(t *testing.T) {
	e, d := newOpusPair(t, codec.AudioEncoderConfig{BitRate: 16000}, codec.AudioDecoderConfig{})
	in := sine(48000, 48000, 440, 1000)
	second := func() int {
		pkts, err := e.Encode(in)
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		var bytes int
		for _, p := range pkts {
			bytes += len(p.Data)
			if _, err := d.Decode(p.Data); err != nil {
				t.Fatalf("Decode: %v", err)
			}
		}
		return bytes
	}
	low := second()
	if err := e.SetBitRate(128000); err != nil {
		t.Fatalf("SetBitRate: %v", err)
	}
	if e.BitRate() != 128000 {
		t.Fatalf("BitRate = %d after SetBitRate(128000)", e.BitRate())
	}
	high := second()
	t.Logf("16 kbps: %d bytes a second; 128 kbps: %d", low, high)
	if low*8 < 8000 || low*8 > 24000 {
		t.Errorf("16 kbps gave %d bit a second", low*8)
	}
	if high < low*4 {
		t.Errorf("128 kbps gave %d bytes a second, 16 kbps %d", high, low)
	}
	for _, bps := range []int{0, 499, 512001, -1} {
		if err := e.SetBitRate(bps); err == nil {
			t.Errorf("SetBitRate(%d) succeeded", bps)
		}
	}
}

// TestOpusDecoderMix decodes a 48 kHz stereo stream to 24 kHz mono.
func TestOpusDecoderMix(t *testing.T) {
	e, d := newOpusPair(t, codec.AudioEncoderConfig{}, codec.AudioDecoderConfig{SampleRate: 24000, Channels: 1})
	pkts, err := e.Encode(sine(48000, 48000, 440, 440))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var out []float32
	for _, p := range pkts {
		pcm, err := d.Decode(p.Data)
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		out = append(out, pcm...)
	}
	if len(out) < 24000-64 || len(out) > 24000 {
		t.Fatalf("decoded %d samples, want about 24000", len(out))
	}
	x := channel(out, 1, 0)[2400:]
	if f := peak(x, 24000); math.Abs(f-440) > 5 {
		t.Errorf("mono mix peaks at %.0f Hz, want 440", f)
	}
	if r := rms(x); r < 0.25 || r > 0.45 {
		t.Errorf("mono mix RMS %.3f, want about 0.35", r)
	}
	d.Reset()
	if pcm, err := d.Decode(pkts[0].Data); err != nil || len(pcm) == 0 {
		t.Errorf("Decode after Reset = %d samples, %v", len(pcm), err)
	}
}

func TestAudioConfigErrors(t *testing.T) {
	for _, cfg := range []codec.AudioEncoderConfig{
		{Codec: "aac"},
		{SampleRate: 44100},
		{Channels: 3},
		{Channels: -1},
		{BitRate: 100},
		{Channels: 1, BitRate: 300000},
		{FrameDuration: 15 * time.Millisecond},
		{FrameDuration: 120 * time.Millisecond},
	} {
		if e, err := codec.NewAudioEncoder(cfg); err == nil {
			e.Close()
			t.Errorf("NewAudioEncoder(%+v) succeeded", cfg)
		}
	}
	for _, cfg := range []codec.AudioDecoderConfig{
		{Codec: "aac"},
		{SampleRate: 4000},
		{Channels: 6},
	} {
		if d, err := codec.NewAudioDecoder(cfg); err == nil {
			d.Close()
			t.Errorf("NewAudioDecoder(%+v) succeeded", cfg)
		}
	}
}

func TestAudioErrors(t *testing.T) {
	e, d := newOpusPair(t, codec.AudioEncoderConfig{}, codec.AudioDecoderConfig{})
	if _, err := e.Encode(make([]float32, 3)); err == nil {
		t.Error("Encode of 3 stereo samples succeeded")
	}
	if pcm, err := d.Decode(nil); err != nil || pcm != nil {
		t.Errorf("Decode(nil) = %d samples, %v", len(pcm), err)
	}
	// A code 3 packet that says it holds no frames.
	if _, err := d.Decode([]byte{0x03, 0x00}); err == nil {
		t.Error("Decode of a malformed packet succeeded")
	}
	// The decoder goes on after a malformed packet.
	pkts, err := e.Encode(sine(48000, e.FrameSize(), 440, 440))
	if err != nil || len(pkts) != 1 {
		t.Fatalf("Encode = %d packets, %v", len(pkts), err)
	}
	if pcm, err := d.Decode(pkts[0].Data); err != nil || len(pcm) != e.FrameSize()*2 {
		t.Errorf("Decode after a malformed packet = %d samples, %v", len(pcm), err)
	}

	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := e.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if _, err := e.Encode(make([]float32, 960)); err == nil {
		t.Error("Encode after Close succeeded")
	}
	if _, err := e.EncodeInt16(make([]int16, 960)); err == nil {
		t.Error("EncodeInt16 after Close succeeded")
	}
	if _, err := e.Flush(); err == nil {
		t.Error("Flush after Close succeeded")
	}
	if err := e.SetBitRate(64000); err == nil {
		t.Error("SetBitRate after Close succeeded")
	}
	if err := d.Close(); err != nil {
		t.Fatalf("decoder Close: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Errorf("second decoder Close: %v", err)
	}
	if _, err := d.Decode(pkts[0].Data); err == nil {
		t.Error("Decode after Close succeeded")
	}
	if _, err := d.DecodeInt16(pkts[0].Data); err == nil {
		t.Error("DecodeInt16 after Close succeeded")
	}
	d.Reset()
}
