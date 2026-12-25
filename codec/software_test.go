package codec

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// softwareCodecs are the codecs with a software encoder on every platform
// whose libraries hold it, and the software decoder of each.
var softwareCodecs = []struct{ codec, encoder, decoder string }{
	{AV1, "libaom-av1", "libdav1d"},
	{VP8, "libvpx", "vp8"},
}

// Encoders and Decoders list the software encoders and decoders the
// libraries hold, after hardware's, and SoftwareOnly opens them; what the
// libraries lack, as releases before ffmpeg-9.1-2 do, is neither listed nor
// opened.
func TestSoftwareCodecs(t *testing.T) {
	encs, err := Encoders()
	if err != nil {
		t.Fatal(err)
	}
	decs, err := Decoders()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range softwareCodecs {
		has := ffmpeg.HasEncoder(tc.encoder)
		if listed := slices.Contains(encs, Capability{Codec: tc.codec, Name: tc.encoder}); listed != has {
			t.Errorf("Encoders lists %s %v, the libraries hold it %v: %+v", tc.encoder, listed, has, encs)
		}
		enc, err := NewEncoder(EncoderConfig{Codec: tc.codec, Name: tc.encoder, SoftwareOnly: true, Width: 64, Height: 64})
		if (err == nil) != has {
			t.Errorf("NewEncoder(%s) = %v, the libraries hold it %v", tc.encoder, err, has)
		}
		if err == nil {
			if enc.Name() != tc.encoder || enc.Hardware() {
				t.Errorf("opened %s (hw=%v)", enc.Name(), enc.Hardware())
			}
			enc.Close()
		}
		has = ffmpeg.HasDecoder(tc.decoder)
		if listed := slices.Contains(decs, Capability{Codec: tc.codec, Name: tc.decoder}); listed != has {
			t.Errorf("Decoders lists %s %v, the libraries hold it %v: %+v", tc.decoder, listed, has, decs)
		}
		dec, err := NewDecoder(DecoderConfig{Codec: tc.codec, SoftwareOnly: true})
		if (err == nil) != has {
			t.Errorf("NewDecoder(%s) = %v, the libraries hold %s %v", tc.codec, err, tc.decoder, has)
		}
		if err == nil {
			dec.Close()
		}
	}
}

// Software encoders give each frame's unit at once under a load that fills
// their rate, at every size: none is dropped, delayed or merged.
func TestSoftwareEncodersKeepFrames(t *testing.T) {
	if err := ffmpeg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range softwareCodecs {
		if !ffmpeg.HasEncoder(tc.encoder) || softwareDecoder(tc.codec) == "" {
			t.Logf("no %s here", tc.encoder)
			continue
		}
		for _, size := range [][2]int{{16, 16}, {66, 50}, {320, 180}, {1280, 720}} {
			w, h := size[0], size[1]
			enc, err := NewEncoder(EncoderConfig{Codec: tc.codec, Name: tc.encoder, Width: w, Height: h, BitRate: 300_000})
			if err != nil {
				t.Errorf("%s at %dx%d: %v", tc.encoder, w, h, err)
				continue
			}
			dec := newDecoder(t, DecoderConfig{Codec: tc.codec, SoftwareOnly: true})
			frames := noiseFrames(w, h, 4)
			for i := range 40 {
				au, err := enc.Encode(frames[i%len(frames)], i == 20)
				if err != nil || len(au.Data) == 0 || au.PTS != int64(i) {
					t.Fatalf("%s at %dx%d: frame %d gave %d bytes of %d, %v", tc.encoder, w, h, i, len(au.Data), au.PTS, err)
				}
				if i%20 == 0 && !au.Keyframe {
					t.Errorf("%s at %dx%d: frame %d is no keyframe", tc.encoder, w, h, i)
				}
				f, err := dec.DecodeNV12(au.Data)
				if err != nil || f == nil || f.Width != w || f.Height != h {
					t.Fatalf("%s at %dx%d: frame %d decodes to %v, %v", tc.encoder, w, h, i, f, err)
				}
			}
			enc.Close()
		}
	}
}

// Every encoder keeps the colors of BGRA frames, whichever matrix its
// streams stand for. Media Foundation's H.264 names none, so the frames have
// the 720 rows from which Decode takes that as BT.709.
func TestEncodersKeepColor(t *testing.T) {
	const w, h = 1280, 720
	patches := [][3]byte{{200, 30, 30}, {30, 200, 30}, {30, 30, 200}, {200, 200, 30}, {30, 200, 200}, {200, 30, 200}, {128, 128, 128}, {230, 230, 230}}
	data := make([]byte, w*h*4)
	patch := w / len(patches)
	for i := 0; i < len(data); i += 4 {
		p := patches[i/4%w/patch]
		data[i], data[i+1], data[i+2], data[i+3] = p[2], p[1], p[0], 0xff
	}
	encs, err := Encoders()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range encs {
		enc, err := NewEncoder(EncoderConfig{Codec: c.Codec, Name: c.Name, SoftwareOnly: !c.Hardware, Width: w, Height: h})
		if err != nil {
			t.Errorf("%+v: %v", c, err)
			continue
		}
		t.Run(fmt.Sprintf("%s hw=%v", c.Name, c.Hardware), func(t *testing.T) {
			defer enc.Close()
			dec, err := NewDecoder(DecoderConfig{Codec: c.Codec})
			if err != nil {
				t.Skip(err)
			}
			defer dec.Close()
			for i := range 32 { // for the encoders that delay frames
				au, err := enc.Encode(Frame{Format: BGRA, Width: w, Height: h, Data: data}, i == 0)
				if err != nil {
					t.Fatal(err)
				}
				if len(au.Data) == 0 {
					continue
				}
				img, err := dec.Decode(au.Data)
				if err != nil {
					t.Fatal(err)
				}
				if img == nil {
					continue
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
}
