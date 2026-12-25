package codec

import (
	"slices"
	"testing"
)

// TestSamples decodes the keyframes hardware is probed with in software and
// on every device the machine has, and checks Decoders lists the devices
// that decode them.
func TestSamples(t *testing.T) {
	decs, err := Decoders()
	if err != nil {
		t.Fatalf("Decoders: %v", err)
	}
	for _, c := range codecs {
		if samples[c] == nil {
			if hw := slices.IndexFunc(decs, func(d Capability) bool { return d.Codec == c && d.Hardware }); hw >= 0 {
				t.Errorf("Decoders lists %+v, which no sample tells", decs[hw])
			}
			continue
		}
		names := []string{softwareDecoder(c)}
		for _, hw := range hardwareDecodeDevices() {
			decodes := hardwareDecodes(c, hw)
			if listed := slices.Contains(decs, Capability{Codec: c, Name: hw, Hardware: true}); listed != decodes {
				t.Errorf("Decoders lists %s on %s %v, the probe decodes %v", c, hw, listed, decodes)
			}
			if decodes {
				names = append(names, hw)
			}
		}
		for i, name := range names {
			if name == "" {
				t.Logf("no software %s decoder", c)
				if len(names) == 1 {
					if _, err := NewDecoder(DecoderConfig{Codec: c}); err == nil {
						t.Errorf("NewDecoder(%s) opened with no decoder on this machine", c)
					}
				}
				continue
			}
			t.Run(c+"_"+name, func(t *testing.T) {
				dec, err := NewDecoderOn(DecoderConfig{Codec: c}, name)
				if err != nil {
					t.Fatalf("NewDecoder: %v", err)
				}
				defer dec.Close()
				if dec.Hardware() != (i > 0) {
					t.Fatalf("decoder hw=%v", dec.Hardware())
				}
				checkSample(t, dec, samples[c])
			})
		}
	}
}

// checkSample checks that dec decodes sample, AV1's gradient or a grey
// picture.
func checkSample(t *testing.T, dec *Decoder, sample []byte) {
	t.Helper()
	f, err := dec.DecodeNV12(sample)
	if err != nil || f == nil {
		t.Fatalf("DecodeNV12 gave %v, %v", f, err)
	}
	size := f.Width
	if f.Height != size || size != 128 && size != 160 {
		t.Fatalf("decoded %dx%d", f.Width, f.Height)
	}
	var sum int
	for y := range size {
		for x := range size {
			want := 128
			if size == 128 {
				want = (x+y)/2 + 16
			}
			sum += max(int(f.Data[y*f.Stride+x])-want, want-int(f.Data[y*f.Stride+x]))
		}
	}
	if mean := float64(sum) / float64(size*size); mean > 4 {
		t.Errorf("Y plane differs from the sample's by %.1f on average", mean)
	}
	dec.Flush()
	img, err := dec.Decode(sample)
	if err != nil || img == nil || img.Bounds().Dx() != size {
		t.Fatalf("Decode gave %v, %v", img, err)
	}
}
