package codec

import (
	"slices"
	"testing"
)

// TestAV1Probe decodes the AV1 keyframe Decoders probes hardware with, on
// whichever AV1 decoder the machine has, and checks Decoders agrees.
func TestAV1Probe(t *testing.T) {
	decs, err := Decoders()
	if err != nil {
		t.Fatalf("Decoders: %v", err)
	}
	hw := platformHWDecodeDevice()
	hwAV1 := hw != "" && hardwareDecodes(AV1, hw)
	listed := slices.ContainsFunc(decs, func(c Capability) bool { return c.Codec == AV1 && c.Hardware })
	if listed != hwAV1 {
		t.Errorf("Decoders lists hardware AV1 %v, the probe decodes %v", listed, hwAV1)
	}
	sw := softwareDecoder(AV1)
	t.Logf("AV1: hardware %v on %q, software decoder %q", hwAV1, hw, sw)
	if !hwAV1 && sw == "" {
		if _, err := NewDecoder(DecoderConfig{Codec: AV1}); err == nil {
			t.Error("NewDecoder(AV1) opened with no AV1 decoder on this machine")
		}
		t.Skip("no AV1 decoder on this machine")
	}

	dec, err := NewDecoder(DecoderConfig{Codec: AV1})
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer dec.Close()
	if dec.Hardware() != hwAV1 {
		t.Errorf("decoder hw=%v, want %v", dec.Hardware(), hwAV1)
	}
	f, err := dec.DecodeNV12(av1Probe)
	if err != nil || f == nil {
		t.Fatalf("DecodeNV12 gave %v, %v", f, err)
	}
	if f.Width != 128 || f.Height != 128 {
		t.Fatalf("decoded %dx%d, want 128x128", f.Width, f.Height)
	}
	// The probe is the gradient (x+y)/2+16 with neutral chroma.
	var sum int
	for y := range 128 {
		for x := range 128 {
			sum += max(int(f.Data[y*f.Stride+x])-((x+y)/2+16), ((x+y)/2+16)-int(f.Data[y*f.Stride+x]))
		}
	}
	if mean := float64(sum) / (128 * 128); mean > 4 {
		t.Errorf("Y plane differs from the probe's gradient by %.1f on average", mean)
	}
	dec.Flush()
	img, err := dec.Decode(av1Probe)
	if err != nil || img == nil || img.Bounds().Dx() != 128 {
		t.Fatalf("Decode gave %v, %v", img, err)
	}
}
