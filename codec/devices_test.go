package codec

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"
	"unsafe"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// eachDevice runs f for every device type that decodes c here.
func eachDevice(t *testing.T, c string, f func(t *testing.T, hw string)) {
	t.Helper()
	if err := ffmpeg.Load(); err != nil {
		t.Fatal(err)
	}
	none := true
	for _, hw := range hardwareDecodeDevices() {
		if hardwareDecodes(c, hw) {
			none = false
			t.Run(hw, func(t *testing.T) { f(t, hw) })
		}
	}
	if none {
		t.Skipf("no %s hardware decoding here", c)
	}
}

func newDecoderOn(t *testing.T, cfg DecoderConfig, hw string) *Decoder {
	t.Helper()
	d, err := NewDecoderOn(cfg, hw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// Every device gives the stream's samples and color, through changes of
// size, crop and color, without falling back to software.
func TestDevicesDecode(t *testing.T) {
	eachDevice(t, H264, func(t *testing.T, hw string) {
		d := newDecoderOn(t, DecoderConfig{}, hw)
		for i, p := range []pcmPicture{
			{mbw: 20, mbh: 12},
			{mbw: 20, mbh: 12, h: 184},
			{mbw: 20, mbh: 12, h: 176},
			{mbw: 40, mbh: 23, h: 360},
			{mbw: 20, mbh: 15, w: 318, h: 238},
			{mbw: 20, mbh: 12, signal: true, full: true, color: &[3]uint8{1, 13, 1}},
		} {
			p.seed = i
			f, err := d.DecodeNV12(p.unit())
			if err != nil || f == nil {
				t.Fatalf("picture %d: DecodeNV12 = %v, %v", i, f, err)
			}
			checkFrame(t, f, p)
			if p.color != nil && f.Color != colorCases[5].want {
				t.Errorf("color is %+v, want %+v", f.Color, colorCases[5].want)
			}
		}
		if d.dec.HWDevice != hw {
			t.Errorf("the decoder moved to %q", d.dec.HWDevice)
		}
	})
}

// Every device gives software's samples of 10-bit streams: a clip with
// reordered frames, and larger ones, as NVDEC takes none of the clip's size.
func TestDevicesDecode10Bit(t *testing.T) {
	t.Run("clip", func(t *testing.T) { decode10Bit(t, HEVC, hevcUnits(t, "hdr10.mkv")) })
	for _, c := range []string{HEVC, AV1} {
		t.Run("nvenc_"+c, func(t *testing.T) { decode10Bit(t, c, nvenc10Bit(t, c)) })
	}
}

// nvenc10Bit is a 320×240 10-bit stream from NVENC's encoder of c.
func nvenc10Bit(t *testing.T, c string) (units [][]byte) {
	t.Helper()
	const w, h = 320, 240
	if err := ffmpeg.Load(); err != nil {
		t.Fatal(err)
	}
	spec := nvenc(c)
	spec.pixFmt = "p010le"
	enc, err := openChecked(spec, w, h, 60, 8_000_000)
	if err != nil {
		t.Skipf("no 10-bit %s encoder here: %v", c, err)
	}
	defer enc.Close()
	f, pkt := ffmpeg.NewFrame(), ffmpeg.NewPacket()
	defer f.Free()
	defer pkt.Free()
	if err := f.AllocBuffer(w, h, ffmpeg.PixelFormat(spec.pixFmt)); err != nil {
		t.Fatal(err)
	}
	f.SetColor(ffmpeg.ColorSpaceBT709, false)
	for i := range 6 {
		for p, rows := range []int{h, h / 2} {
			data, stride := f.Plane(p)
			for y := range rows {
				for x, row := 0, unsafe.Slice((*uint16)(unsafe.Add(data, y*stride)), w); x < w; x++ {
					row[x] = uint16(200+(x+y+i*8)%600) << 6
				}
			}
		}
		f.SetPTS(int64(i))
		if err := errors.Join(enc.Send(f), enc.Receive(pkt)); err != nil {
			t.Fatal(err)
		}
		units = append(units, bytes.Clone(pkt.Data()))
		pkt.Unref()
	}
	return units
}

func decode10Bit(t *testing.T, c string, units [][]byte) {
	eachDevice(t, c, func(t *testing.T, hw string) {
		sw := newDecoder(t, DecoderConfig{Codec: c, SoftwareOnly: true})
		d := newDecoderOn(t, DecoderConfig{Codec: c}, hw)
		pictures := 0
		for i, unit := range units {
			want, err := sw.receive(unit)
			if err != nil {
				t.Fatal(err)
			}
			ok, err := d.receive(unit)
			if err != nil || ok != want {
				t.Fatalf("unit %d gives a picture %v, %v, in software %v", i, ok, err, want)
			}
			if !ok {
				continue
			}
			if !d.frame.Hardware() {
				t.Skipf("%s does not take this 10-bit stream", hw)
			}
			if err := d.transfer(); err != nil {
				t.Fatal(err)
			}
			w, h := d.swFrame.Width(), d.swFrame.Height()
			wantY, wantUV := p010(sw.frame)
			y, uv := make([]byte, w*2*h), make([]byte, w*2*(h/2))
			if err := errors.Join(copyOut(y, w*2, d.swFrame, 0, w*2, h), copyOut(uv, w*2, d.swFrame, 1, w*2, h/2)); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(y, wantY) || !bytes.Equal(uv, wantUV) {
				t.Errorf("unit %d: the samples are not software's", i)
			}
			var got, soft Frame
			if err := errors.Join(d.toNV12(&got, d.swFrame), sw.toNV12(&soft, sw.frame)); err != nil {
				t.Fatal(err)
			}
			worst := 0
			for j := range got.Data {
				worst = max(worst, int(got.Data[j])-int(soft.Data[j]), int(soft.Data[j])-int(got.Data[j]))
			}
			for j := range got.UV {
				worst = max(worst, int(got.UV[j])-int(soft.UV[j]), int(soft.UV[j])-int(got.UV[j]))
			}
			// swscale dithers P010 and yuv420p10le to 8 bits each its own way.
			if worst > 3 || got.Color != soft.Color {
				t.Errorf("unit %d: as NV12 it differs from software by up to %d, color %+v and %+v", i, worst, got.Color, soft.Color)
			}
			pictures++
		}
		if pictures == 0 {
			t.Error("no pictures decoded")
		}
	})
}

// NVDEC's pictures are in CUDA's memory, which no HardwareFrame describes:
// DecodeHardware leaves each to the other methods, decoded once.
func TestDecodeHardwareOnNVDEC(t *testing.T) {
	if err := ffmpeg.Load(); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(hardwareDecodeDevices(), "cuda") || !hardwareDecodes(H264, "cuda") {
		t.Skip("no NVDEC here")
	}
	d := newDecoderOn(t, DecoderConfig{HardwareFrames: 1}, "cuda")
	for i := range 40 { // more than its surfaces
		p := pcmPicture{mbw: 20, mbh: 12, seed: i}
		for range 2 {
			if f, err := d.DecodeHardware(p.unit()); f != nil || !errors.Is(err, ErrNotHardware) {
				t.Fatalf("picture %d: DecodeHardware = %v, %v", i, f, err)
			}
		}
		if d.pending == nil || d.held.held != 0 {
			t.Fatalf("pending %v with %d frames held", d.pending, d.held.held)
		}
		if i%4 == 3 {
			if img, err := d.Decode(p.unit()); err != nil || img == nil {
				t.Fatalf("picture %d: Decode = %v, %v", i, img, err)
			}
			continue
		}
		f, err := d.DecodeNV12(p.unit())
		if err != nil || f == nil {
			t.Fatalf("picture %d: DecodeNV12 = %v, %v", i, f, err)
		}
		checkFrame(t, f, p)
	}
	if d.dec.HWDevice != "cuda" {
		t.Errorf("the decoder moved to %q", d.dec.HWDevice)
	}
}

// A stream the first device refuses goes to the next that decodes it, or is
// decoded in software: in every case each picture comes out right.
func TestStreamRefused(t *testing.T) {
	d := newDecoder(t, DecoderConfig{HardwareFrames: 1})
	if !d.Hardware() {
		t.Skip("no H.264 hardware decoding here")
	}
	// Wider than the 4096 pixels many devices take of H.264.
	for i, p := range []pcmPicture{{mbw: 20, mbh: 12}, {mbw: 260, mbh: 12, seed: 1}, {mbw: 260, mbh: 12, seed: 2}, {mbw: 20, mbh: 12, seed: 3}} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			f, err := d.DecodeHardware(p.unit())
			t.Logf("on %q: %v", d.dec.HWDevice, err)
			if err == nil {
				defer f.Release()
				checkHardware(t, f, p)
				return
			}
			if !errors.Is(err, ErrNotHardware) {
				t.Fatal(err)
			}
			n, err := d.DecodeNV12(p.unit())
			if err != nil || n == nil {
				t.Fatalf("DecodeNV12 = %v, %v", n, err)
			}
			checkFrame(t, n, p)
		})
	}
}

// A unit that decodes nowhere ends in software with the devices used up,
// and the next keyframe decodes.
func TestDevicesFail(t *testing.T) {
	d := newDecoder(t, DecoderConfig{})
	if _, err := d.DecodeNV12([]byte{0, 0, 0, 1, 0x65, 0x88, 0x10, 0x20, 0x30, 0x40}); err == nil {
		t.Error("a slice without its parameter sets decoded")
	}
	if d.Hardware() || len(d.next) != 0 {
		t.Errorf("the decoder is on %q with %v to try", d.dec.HWDevice, d.next)
	}
	p := pcmPicture{mbw: 20, mbh: 12}
	f, err := d.DecodeNV12(p.unit())
	if err != nil || f == nil {
		t.Fatalf("DecodeNV12 = %v, %v", f, err)
	}
	checkFrame(t, f, p)
}
