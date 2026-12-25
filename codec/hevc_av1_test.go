package codec_test

import (
	"image"
	"runtime"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-media/codec"
)

// makeGradientFrame is a smooth BGRA picture moving two pixels a step, so
// lossy coding and chroma subsampling change it little.
func makeGradientFrame(w, h, step int) codec.Frame {
	stride := w * 4
	buf := make([]byte, stride*h)
	for y := range h {
		for x := range w {
			off := y*stride + x*4
			xs := x + step*2
			buf[off+0] = byte(32 + xs*192/(w+64))       // B
			buf[off+1] = byte(32 + y*192/h)             // G
			buf[off+2] = byte(32 + (xs+y)*192/(w+h+64)) // R
			buf[off+3] = 0xff                           // A
		}
	}
	return codec.Frame{Format: codec.BGRA, Width: w, Height: h, Data: buf, Stride: stride}
}

// capabilitiesOf filters caps to codec c.
func capabilitiesOf(caps []codec.Capability, c string) []codec.Capability {
	var out []codec.Capability
	for _, cap := range caps {
		if cap.Codec == c {
			out = append(out, cap)
		}
	}
	return out
}

// hasParameterSets reports whether a keyframe's access unit carries what a
// decoder joining there needs: H.264's SPS and PPS, HEVC's VPS, SPS and
// PPS, AV1's sequence header or VP8's keyframe header.
func hasParameterSets(c string, data []byte) bool {
	if c == codec.VP8 {
		return len(data) > 10 && data[0]&1 == 0 && data[3] == 0x9d && data[4] == 0x01 && data[5] == 0x2a
	}
	found := map[int]bool{}
	if c == codec.AV1 {
		for _, t := range obuTypes(data) {
			found[t] = true
		}
		return found[1] // OBU_SEQUENCE_HEADER
	}
	for _, nal := range annexBUnits(data) {
		if len(nal) == 0 {
			continue
		}
		if c == codec.HEVC {
			found[int(nal[0]>>1)&0x3f] = true
		} else {
			found[int(nal[0])&0x1f] = true
		}
	}
	if c == codec.HEVC {
		return found[32] && found[33] && found[34]
	}
	return found[7] && found[8]
}

// annexBUnits splits an Annex B stream at its start codes.
func annexBUnits(data []byte) [][]byte {
	var units [][]byte
	start := -1
	for i := 0; i+3 <= len(data); i++ {
		if data[i] == 0 && data[i+1] == 0 && data[i+2] == 1 {
			if start >= 0 {
				end := i
				if end > start && data[end-1] == 0 {
					end--
				}
				units = append(units, data[start:end])
			}
			start = i + 3
			i += 2
		}
	}
	if start >= 0 && start < len(data) {
		units = append(units, data[start:])
	}
	return units
}

// obuTypes lists the OBU types of a low-overhead AV1 temporal unit.
func obuTypes(data []byte) []int {
	var types []int
	for len(data) > 0 {
		h := data[0]
		types = append(types, int(h>>3)&0xf)
		n := 1
		if h&0x4 != 0 { // extension header
			n++
		}
		if h&0x2 == 0 || n > len(data) { // no size field: the rest
			return types
		}
		size, shift := 0, 0
		for n < len(data) {
			b := data[n]
			n++
			size |= int(b&0x7f) << shift
			shift += 7
			if b&0x80 == 0 {
				break
			}
		}
		if n+size > len(data) {
			return types
		}
		data = data[n+size:]
	}
	return types
}

// meanRGBError is the mean absolute difference of img's R, G and B from
// the BGRA frame f's.
func meanRGBError(img *image.RGBA, f codec.Frame) float64 {
	var sum, n int
	for y := range f.Height {
		for x := range f.Width {
			p := img.Pix[y*img.Stride+x*4:]
			s := f.Data[y*f.Stride+x*4:]
			sum += absDiff(p[0], s[2]) + absDiff(p[1], s[1]) + absDiff(p[2], s[0])
			n += 3
		}
	}
	return float64(sum) / float64(n)
}

func absDiff(a, b byte) int {
	if a > b {
		return int(a - b)
	}
	return int(b - a)
}

func TestCodecCapabilities(t *testing.T) {
	encs, err := codec.Encoders()
	if err != nil {
		t.Fatalf("Encoders: %v", err)
	}
	decs, err := codec.Decoders()
	if err != nil {
		t.Fatalf("Decoders: %v", err)
	}
	for _, list := range [][]codec.Capability{encs, decs} {
		// Each codec's capabilities come together, hardware first.
		order := map[string]int{codec.H264: 0, codec.HEVC: 1, codec.AV1: 2, codec.VP8: 3}
		last, sawSoftware := -1, map[string]bool{}
		for _, cap := range list {
			if _, ok := order[cap.Codec]; !ok {
				t.Fatalf("capability %+v has an unknown codec", cap)
			}
			if order[cap.Codec] < last {
				t.Errorf("capability %+v out of codec order in %+v", cap, list)
			}
			last = order[cap.Codec]
			if cap.Hardware && sawSoftware[cap.Codec] {
				t.Errorf("hardware %+v after software in %+v", cap, list)
			}
			if !cap.Hardware {
				sawSoftware[cap.Codec] = true
			}
		}
	}
	for _, c := range []string{codec.H264, codec.HEVC, codec.VP8} {
		var sw bool
		for _, cap := range capabilitiesOf(decs, c) {
			sw = sw || !cap.Hardware
		}
		if !sw {
			t.Errorf("Decoders lists no software %s decoder: %+v", c, decs)
		}
	}
	if runtime.GOOS == "darwin" {
		// Every Mac encodes and decodes HEVC on VideoToolbox, in hardware or
		// Apple's software.
		if len(capabilitiesOf(encs, codec.HEVC)) == 0 {
			t.Errorf("Encoders lists no HEVC encoder on macOS: %+v", encs)
		}
		if decs := capabilitiesOf(decs, codec.HEVC); len(decs) == 0 || !decs[0].Hardware {
			t.Errorf("Decoders lists no VideoToolbox HEVC decoder: %+v", decs)
		}
	}
	for _, c := range []string{codec.H264, codec.HEVC, codec.AV1, codec.VP8} {
		t.Logf("%s encoders: %+v", c, capabilitiesOf(encs, c))
		t.Logf("%s decoders: %+v", c, capabilitiesOf(decs, c))
	}
}

func TestUnsupportedCodec(t *testing.T) {
	if _, err := codec.NewEncoder(codec.EncoderConfig{Codec: "vp9", Width: 64, Height: 64}); err == nil {
		t.Error("NewEncoder took codec vp9")
	}
	if _, err := codec.NewDecoder(codec.DecoderConfig{Codec: "vp9"}); err == nil {
		t.Error("NewDecoder took codec vp9")
	}
}

// TestCodecRoundTrip encodes with every encoder Encoders reports and decodes with every decoder of the codec: no frame is
// held back or reordered, forced keyframes carry their parameter sets or
// sequence header, a fresh decoder joins at a keyframe after a bit-rate
// change, and the pictures match the input.
func TestCodecRoundTrip(t *testing.T) {
	encs, err := codec.Encoders()
	if err != nil {
		t.Fatalf("Encoders: %v", err)
	}
	decs, err := codec.Decoders()
	if err != nil {
		t.Fatalf("Decoders: %v", err)
	}
	for _, c := range []string{codec.H264, codec.HEVC, codec.AV1, codec.VP8} {
		t.Run(c, func(t *testing.T) {
			caps := capabilitiesOf(encs, c)
			if len(caps) == 0 {
				if runtime.GOOS == "darwin" && (c == codec.H264 || c == codec.HEVC) {
					t.Fatalf("no %s encoder on macOS", c)
				}
				t.Skipf("no %s encoder on this machine", c)
			}
			decCaps := capabilitiesOf(decs, c)
			if len(decCaps) == 0 {
				t.Skipf("no %s decoder on this machine", c)
			}
			for _, cap := range caps {
				t.Run(cap.Name, func(t *testing.T) { roundTrip(t, cap, decCaps) })
			}
		})
	}
}

func roundTrip(t *testing.T, cap codec.Capability, decCaps []codec.Capability) {
	const w, h, n, rekey = 640, 360, 12, 6
	enc, err := codec.NewEncoder(codec.EncoderConfig{
		Codec:        cap.Codec,
		Name:         cap.Name,
		SoftwareOnly: !cap.Hardware,
		Width:        w,
		Height:       h,
		FPS:          60,
		BitRate:      6_000_000,
	})
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	defer enc.Close()
	if enc.Name() != cap.Name || enc.Hardware() != cap.Hardware {
		t.Fatalf("opened %s (hw=%v), want %s (hw=%v)", enc.Name(), enc.Hardware(), cap.Name, cap.Hardware)
	}

	frames := make([]codec.Frame, n)
	var units []codec.AccessUnit
	lastPTS := int64(-1)
	for i := range n {
		frames[i] = makeGradientFrame(w, h, i)
		if i == rekey {
			if err := enc.SetBitRate(3_000_000); err != nil {
				t.Fatalf("SetBitRate: %v", err)
			}
		}
		au, err := enc.Encode(frames[i], i == 0 || i == rekey)
		if err != nil {
			t.Fatalf("frame %d Encode: %v", i, err)
		}
		if len(au.Data) == 0 {
			continue
		}
		if au.PTS <= lastPTS || au.PTS > int64(i) {
			t.Fatalf("frame %d gave PTS %d after %d: frames reordered or held back", i, au.PTS, lastPTS)
		}
		lastPTS = au.PTS
		if (au.PTS == 0 || au.PTS == rekey) && !au.Keyframe {
			t.Errorf("frame %d was forced to be a keyframe but is not", au.PTS)
		}
		if au.Keyframe && !hasParameterSets(cap.Codec, au.Data) {
			t.Errorf("keyframe %d carries no inline parameter sets or sequence header", au.PTS)
		}
		units = append(units, au)
	}
	if lastPTS < rekey {
		t.Fatalf("encoder gave units up to PTS %d of %d frames", lastPTS, n)
	}

	for _, dc := range decCaps {
		t.Run("decode_"+dc.Name, func(t *testing.T) {
			dec, err := codec.NewDecoderOn(codec.DecoderConfig{Codec: cap.Codec}, dc.Name)
			if err != nil {
				t.Fatalf("NewDecoder: %v", err)
			}
			defer dec.Close()
			decoded := 0
			for _, au := range units {
				img, err := dec.Decode(au.Data)
				if err != nil {
					t.Fatalf("PTS %d Decode: %v", au.PTS, err)
				}
				if img == nil {
					continue
				}
				decoded++
				if img.Bounds().Dx() != w || img.Bounds().Dy() != h {
					t.Fatalf("decoded %v, want %dx%d", img.Bounds(), w, h)
				}
				if e := meanRGBError(img, frames[au.PTS]); e > 10 {
					t.Errorf("PTS %d differs from its input by %.1f on average", au.PTS, e)
				}
			}
			if decoded < len(units)-1 {
				t.Errorf("decoded %d pictures of %d units (hw=%v)", decoded, len(units), dec.Hardware())
			}

			// A decoder joining at the forced keyframe after the bit-rate
			// change shows a picture at once.
			joined, err := codec.NewDecoderOn(codec.DecoderConfig{Codec: cap.Codec}, dc.Name)
			if err != nil {
				t.Fatalf("NewDecoder: %v", err)
			}
			defer joined.Close()
			var got *image.RGBA
			for _, au := range units {
				if au.PTS < rekey {
					continue
				}
				if got, err = joined.Decode(au.Data); err != nil {
					t.Fatalf("joined at PTS %d: %v", au.PTS, err)
				}
				if got != nil {
					if e := meanRGBError(got, frames[au.PTS]); e > 10 {
						t.Errorf("joined PTS %d differs from its input by %.1f on average", au.PTS, e)
					}
					break
				}
			}
			if got == nil {
				t.Error("a decoder joining at the forced keyframe gave no picture")
			}
		})
	}
}

// nv12ToRGB converts one NV12 sample to RGB with limited-range m, or BT.709
// where Media Foundation's streams do not say.
func nv12ToRGB(m codec.ColorMatrix, y, u, v byte) (r, g, b int) {
	kr, kb, ok := m.Coefficients()
	if !ok {
		kr, kb, _ = codec.MatrixBT709.Coefficients()
	}
	kg := 1 - kr - kb
	yf := (float64(y) - 16) * 255 / 219
	uf := (float64(u) - 128) * 255 / 224
	vf := (float64(v) - 128) * 255 / 224
	clamp := func(f float64) int { return max(0, min(255, int(f+0.5))) }
	return clamp(yf + 2*(1-kr)*vf), clamp(yf - 2*(1-kb)*kb/kg*uf - 2*(1-kr)*kr/kg*vf), clamp(yf + 2*(1-kb)*uf)
}

// TestDecodeNV12 decodes the same units with Decode and DecodeNV12, on
// hardware and in software, for every codec with an encoder here, and
// checks that the NV12 planes convert to Decode's pixels and that hardware
// and software give the same planes.
func TestDecodeNV12(t *testing.T) {
	const w, h, n = 1280, 720, 6
	encs, err := codec.Encoders()
	if err != nil {
		t.Fatalf("Encoders: %v", err)
	}
	decs, err := codec.Decoders()
	if err != nil {
		t.Fatalf("Decoders: %v", err)
	}
	for _, c := range []string{codec.H264, codec.HEVC, codec.AV1, codec.VP8} {
		t.Run(c, func(t *testing.T) {
			caps, decCaps := capabilitiesOf(encs, c), capabilitiesOf(decs, c)
			if len(caps) == 0 || len(decCaps) == 0 {
				t.Skipf("no %s encoder and decoder on this machine", c)
			}
			enc, err := codec.NewEncoder(codec.EncoderConfig{Codec: c, Width: w, Height: h, FPS: 60, BitRate: 10_000_000})
			if err != nil {
				t.Fatalf("NewEncoder: %v", err)
			}
			defer enc.Close()
			var units [][]byte
			for i := range n {
				au, err := enc.Encode(makeGradientFrame(w, h, i), i == 0)
				if err != nil {
					t.Fatalf("Encode %d: %v", i, err)
				}
				if len(au.Data) > 0 {
					units = append(units, au.Data)
				}
			}

			planes := map[string][]*codec.Frame{}
			for _, dc := range decCaps {
				t.Run(dc.Name, func(t *testing.T) {
					rgbaDec, err := codec.NewDecoderOn(codec.DecoderConfig{Codec: c}, dc.Name)
					if err != nil {
						t.Fatalf("NewDecoder: %v", err)
					}
					defer rgbaDec.Close()
					nv12Dec, err := codec.NewDecoderOn(codec.DecoderConfig{Codec: c}, dc.Name)
					if err != nil {
						t.Fatalf("NewDecoder: %v", err)
					}
					defer nv12Dec.Close()
					if nv12Dec.Hardware() != dc.Hardware {
						t.Fatalf("decoder hw=%v, want %v", nv12Dec.Hardware(), dc.Hardware)
					}
					for i, unit := range units {
						img, err := rgbaDec.Decode(unit)
						if err != nil {
							t.Fatalf("unit %d Decode: %v", i, err)
						}
						f, err := nv12Dec.DecodeNV12(unit)
						if err != nil {
							t.Fatalf("unit %d DecodeNV12: %v", i, err)
						}
						if (img == nil) != (f == nil) {
							t.Fatalf("unit %d: Decode gave %v, DecodeNV12 %v", i, img != nil, f != nil)
						}
						if f == nil {
							continue
						}
						checkNV12(t, f, w, h)
						compareNV12RGBA(t, i, f, img)
						planes[dc.Name] = append(planes[dc.Name], f)
					}
					if len(planes[dc.Name]) == 0 {
						t.Fatal("no pictures decoded")
					}
				})
			}
			// Software is last, where the libraries have it.
			sw := decCaps[len(decCaps)-1]
			for _, dc := range decCaps {
				if sw.Hardware || !dc.Hardware {
					continue
				}
				hw, sw := planes[dc.Name], planes[sw.Name]
				for i := range min(len(hw), len(sw)) {
					d, n := 0, 0
					for j := range hw[i].Data {
						d = max(d, absDiff(hw[i].Data[j], sw[i].Data[j]))
					}
					for j := range hw[i].UV {
						n = max(n, absDiff(hw[i].UV[j], sw[i].UV[j]))
					}
					if d > 0 || n > 0 {
						t.Errorf("picture %d: %s and software NV12 differ by up to %d in Y and %d in UV", i, dc.Name, d, n)
					}
				}
			}
		})
	}
}

func checkNV12(t *testing.T, f *codec.Frame, w, h int) {
	t.Helper()
	if f.Format != codec.NV12 || f.Width != w || f.Height != h {
		t.Fatalf("DecodeNV12 gave %v %dx%d, want nv12 %dx%d", f.Format, f.Width, f.Height, w, h)
	}
	if f.Stride < w || len(f.Data) < f.Stride*(h-1)+w {
		t.Fatalf("Y plane of %d bytes, stride %d, too small", len(f.Data), f.Stride)
	}
	if f.UVStride < w || len(f.UV) < f.UVStride*(h/2-1)+w {
		t.Fatalf("UV plane of %d bytes, stride %d, too small", len(f.UV), f.UVStride)
	}
}

// compareNV12RGBA converts f to RGB and compares it with Decode's picture
// of the same unit: only rounding and chroma upsampling may differ. swscale
// rounds NV12 down by almost 2 levels on x86, more than yuv420p.
func compareNV12RGBA(t *testing.T, i int, f *codec.Frame, img *image.RGBA) {
	t.Helper()
	var sum, n, worst int
	for y := range f.Height {
		for x := range f.Width {
			uv := f.UV[(y/2)*f.UVStride+(x/2)*2:]
			r, g, b := nv12ToRGB(f.Color.Matrix, f.Data[y*f.Stride+x], uv[0], uv[1])
			p := img.Pix[y*img.Stride+x*4:]
			for k, v := range [3]int{r, g, b} {
				d := v - int(p[k])
				d = max(d, -d)
				sum += d
				worst = max(worst, d)
				n++
			}
		}
	}
	mean := float64(sum) / float64(n)
	if mean > 2.5 || worst > 24 {
		t.Errorf("unit %d: NV12 differs from RGBA by %.2f on average, %d at most", i, mean, worst)
	}
}

// TestMeasureDecodeNV12 logs what DecodeNV12 saves over Decode per 1080p
// picture on the default (hardware first) decoder.
func TestMeasureDecodeNV12(t *testing.T) {
	const w, h, n = 1920, 1080, 30
	enc, err := codec.NewEncoder(codec.EncoderConfig{Width: w, Height: h, FPS: 60, BitRate: 12_000_000})
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	defer enc.Close()
	var units [][]byte
	for i := range n {
		au, err := enc.Encode(makeGradientFrame(w, h, i), i == 0)
		if err != nil {
			t.Fatalf("Encode %d: %v", i, err)
		}
		if len(au.Data) > 0 {
			units = append(units, au.Data)
		}
	}
	measure := func(name string, decode func(*codec.Decoder, []byte) (bool, error)) (time.Duration, bool) {
		dec, err := codec.NewDecoder(codec.DecoderConfig{})
		if err != nil {
			t.Fatalf("NewDecoder: %v", err)
		}
		defer dec.Close()
		start, pictures := time.Now(), 0
		for i, unit := range units {
			got, err := decode(dec, unit)
			if err != nil {
				t.Fatalf("%s unit %d (hw=%v): %v", name, i, dec.Hardware(), err)
			}
			if got {
				pictures++
			}
		}
		if pictures == 0 {
			t.Fatal("no pictures decoded")
		}
		return time.Since(start) / time.Duration(pictures), dec.Hardware()
	}
	rgba, hw := measure("Decode", func(d *codec.Decoder, u []byte) (bool, error) { img, err := d.Decode(u); return img != nil, err })
	nv12, _ := measure("DecodeNV12", func(d *codec.Decoder, u []byte) (bool, error) { f, err := d.DecodeNV12(u); return f != nil, err })
	t.Logf("1080p H.264 decode (hw=%v): Decode %s, DecodeNV12 %s a picture", hw, fmtDur(rgba), fmtDur(nv12))
}
