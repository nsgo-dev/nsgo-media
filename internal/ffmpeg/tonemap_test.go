package ffmpeg

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"unsafe"
)

func decodeFirstHDRFrame(t *testing.T, name string) (trc, primaries, space int32, hdr bool, rgba []byte) {
	t.Helper()
	mustLoad(t)
	in, err := Open(fixture(t, name), nil, new(atomic.Bool))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	st := in.Format.Streams()[0]
	dec, err := NewDecoder(st.Params(), st.TimeBase(), 0, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	pkt, frame := NewPacket(), NewFrame()
	defer pkt.Free()
	defer frame.Free()
	var scaler Scaler
	defer scaler.Close()

	for {
		err := in.Format.ReadPacket(pkt)
		if IsEOF(err) {
			_ = dec.Send(nil)
		} else if err != nil {
			t.Fatal(err)
		} else {
			if pkt.StreamIndex() != st.Index() {
				pkt.Unref()
				continue
			}
			_ = dec.Send(pkt)
			pkt.Unref()
		}
		if err := dec.Receive(frame); err == nil {
			w, h := frame.Width(), frame.Height()
			buf := Alloc(w * h * 4)
			defer Free(buf)
			if err := scaler.Scale(frame, buf, w*4, w, h); err != nil {
				t.Fatal(err)
			}
			out := make([]byte, w*h*4)
			copy(out, unsafe.Slice((*byte)(buf), len(out)))
			return frame.ColorTrc(), frame.ColorPrimaries(), frame.ColorSpace(), frame.HDR(), out
		} else if IsEOF(err) {
			t.Fatalf("%s: no frame decoded", name)
		}
	}
}

func pixelAt(rgba []byte, w, x, y int) (r, g, b, a uint8) {
	o := (y*w + x) * 4
	return rgba[o], rgba[o+1], rgba[o+2], rgba[o+3]
}

func TestHDRToneMapClips(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantTrc int32
	}{
		{"hdr10.mkv", ColorTrcSMPTE2084},
		{"hlg.mkv", ColorTrcARIBSTDB67},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trc, pri, space, hdr, rgba := decodeFirstHDRFrame(t, tc.name)
			if !hdr || trc != tc.wantTrc || pri != ColorPrimariesBT2020 || space != ColorSpaceBT2020NCL {
				t.Fatalf("metadata hdr=%v trc=%d pri=%d space=%d, want hdr=true trc=%d pri=%d space=%d",
					hdr, trc, pri, space, tc.wantTrc, ColorPrimariesBT2020, ColorSpaceBT2020NCL)
			}
			// Top-left (40, 22): 203-nit reference white, tone-mapped bright (not dull gray ~148).
			wr, wg, wb, wa := pixelAt(rgba, 160, 40, 22)
			if wr < 210 || wg < 210 || wb < 210 || wa != 255 {
				t.Errorf("reference white = (%d,%d,%d,%d), want >= 210", wr, wg, wb, wa)
			}
			// Top-right (120, 22): 1000-nit peak highlight, brighter than reference white.
			pr, pg, pb, _ := pixelAt(rgba, 160, 120, 22)
			if pr < 245 || pg < 245 || pb < 245 || pr <= wr {
				t.Errorf("peak white = (%d,%d,%d), want >= 245 and > ref white (%d)", pr, pg, pb, wr)
			}
			// Bottom-left (40, 67): black.
			kr, kg, kb, _ := pixelAt(rgba, 160, 40, 67)
			if kr > 10 || kg > 10 || kb > 10 {
				t.Errorf("black = (%d,%d,%d), want <= 10", kr, kg, kb)
			}
			// Bottom-middle (100, 67): mid-gray, strictly between black and reference white.
			mr, mg, mb, _ := pixelAt(rgba, 160, 100, 67)
			if mr < 80 || mr > 175 || mg < 80 || mg > 175 || mb < 80 || mb > 175 {
				t.Errorf("mid-gray = (%d,%d,%d), want in [80, 175]", mr, mg, mb)
			}
			// Bottom-right (140, 67): BT.2020 red, saturated red after gamut mapping.
			rr, rg, rb, _ := pixelAt(rgba, 160, 140, 67)
			if rr < 200 || rg > 40 || rb > 40 {
				t.Errorf("BT.2020 red = (%d,%d,%d), want R>=200, G<=40, B<=40", rr, rg, rb)
			}
		})
	}
}

func TestSDRClipIsNotHDR(t *testing.T) {
	_, _, _, hdr, _ := decodeFirstHDRFrame(t, "av.mkv")
	if hdr {
		t.Fatal("av.mkv reported HDR=true, want false")
	}
}

func TestToneMapHLGLUTAccuracy(t *testing.T) {
	initToneMap()
	// Check every 12-bit HLG grayscale and saturated color value above the knee
	// against the exact bt2390Linear formula.
	for i := range 4096 {
		r := hlgInvLUT[i]
		if r <= 0 {
			continue
		}
		yi := min(int(r*4095.0+0.5), 4095)
		m := r * hlgOOTFLUT[yi]
		got := hlgScale(m)
		var want float32
		if m <= bt2390KneeL {
			want = sdrWhiteScale
		} else {
			want = float32(bt2390Linear(float64(m))) / m
		}
		got8 := toSRGB8(m * got)
		want8 := toSRGB8(m * want)
		if got8 != want8 {
			t.Fatalf("i=%d m=%g: LUT sRGB8=%d, exact sRGB8=%d (gotScale=%g wantScale=%g)", i, m, got8, want8, got, want)
		}
	}
}

func TestToneMapRGBA64Parity(t *testing.T) {
	initToneMap()
	for _, tc := range []struct {
		name      string
		trc       int32
		primaries int32
		w, h      int
	}{
		{"PQ_BT2020", ColorTrcSMPTE2084, ColorPrimariesBT2020, 67, 53},
		{"PQ_BT709", ColorTrcSMPTE2084, ColorPrimariesBT709, 67, 53},
		{"HLG_BT2020", ColorTrcARIBSTDB67, ColorPrimariesBT2020, 67, 53},
		{"HLG_BT709", ColorTrcARIBSTDB67, ColorPrimariesBT709, 67, 53},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := makeHDR1080p(tc.w, tc.h)
			// Include pure black and peak white pixels explicitly.
			for k := range 8 {
				src[k] = 0
			}
			for k := range 8 {
				src[8+k] = 0xff
			}
			dst := make([]byte, tc.w*tc.h*4)
			toneMapRGBA64(dst, tc.w*4, src, tc.w, tc.h, tc.trc, tc.primaries)

			bt2020 := tc.primaries == ColorPrimariesBT2020
			hlg := tc.trc == ColorTrcARIBSTDB67
			for y := range tc.h {
				for x := range tc.w {
					so := (y*tc.w + x) * 8
					do := (y*tc.w + x) * 4
					ri := binary.LittleEndian.Uint16(src[so:]) >> 4
					gi := binary.LittleEndian.Uint16(src[so+2:]) >> 4
					bi := binary.LittleEndian.Uint16(src[so+4:]) >> 4
					var r, g, b float32
					if !hlg {
						mi := max(ri, max(gi, bi))
						scale := pqScaleLUT[mi]
						r = pqEOTFLUT[ri] * scale
						g = pqEOTFLUT[gi] * scale
						b = pqEOTFLUT[bi] * scale
					} else {
						r, g, b = hlgInvLUT[ri], hlgInvLUT[gi], hlgInvLUT[bi]
						ys := 0.2627*r + 0.6780*g + 0.0593*b
						if ys <= 0 {
							if dst[do] != 0 || dst[do+1] != 0 || dst[do+2] != 0 || dst[do+3] != 255 {
								t.Fatalf("(%d,%d) black got %v", x, y, dst[do:do+4])
							}
							continue
						}
						yi := min(int(ys*4095.0+0.5), 4095)
						ootf := hlgOOTFLUT[yi]
						r *= ootf
						g *= ootf
						b *= ootf
						scale := hlgScale(max(r, max(g, b)))
						r *= scale
						g *= scale
						b *= scale
					}
					if bt2020 {
						r7 := 1.6604910*r - 0.5876411*g - 0.0728499*b
						g7 := -0.1245505*r + 1.1328999*g - 0.0083494*b
						b7 := -0.0181508*r - 0.1005789*g + 1.1187297*b
						r, g, b = r7, g7, b7
					}
					wr, wg, wb := toSRGB8(r), toSRGB8(g), toSRGB8(b)
					if dst[do] != wr || dst[do+1] != wg || dst[do+2] != wb || dst[do+3] != 255 {
						t.Fatalf("(%d,%d) got (%d,%d,%d,%d) want (%d,%d,%d,255)",
							x, y, dst[do], dst[do+1], dst[do+2], dst[do+3], wr, wg, wb)
					}
				}
			}
		})
	}
}

func TestToneMapSRGBClampedLUTParity(t *testing.T) {
	initToneMap()
	for i := -3000; i <= 7000; i++ {
		c := float32(i) / 4095.0
		got := srgbClampedLUT[(int32(c*4095.0+0.5)+4096)&0x3fff]
		want := toSRGB8(c)
		if got != want {
			t.Fatalf("c=%g (i=%d): srgbClampedLUT=%d, toSRGB8=%d", c, i, got, want)
		}
	}
	// Also test boundary values near 0 and 1.
	for _, c := range []float32{-0.6605, -0.001, -0.0003, -0.0001, -1e-6, 0, 1e-6, 0.0001, 0.0003, 0.9997, 0.9999, 1.0, 1.0001, 1.0003, 1.6605} {
		got := srgbClampedLUT[(int32(c*4095.0+0.5)+4096)&0x3fff]
		want := toSRGB8(c)
		if got != want {
			t.Fatalf("boundary c=%g: srgbClampedLUT=%d, toSRGB8=%d", c, got, want)
		}
	}
}

func TestCheckErrSentinels(t *testing.T) {
	if check(0) != nil || check(42) != nil {
		t.Fatal("non-negative code returned error")
	}
	for _, want := range []Error{ErrAgain, ErrEOF, ErrExit, ErrInvalidData} {
		got := check(int32(want))
		if !errors.Is(got, want) {
			t.Errorf("check(%d) does not match errors.Is", want)
		}
		if got != want {
			t.Errorf("check(%d) != %d", want, want)
		}
		var e Error
		if !errors.As(got, &e) || e != want {
			t.Errorf("errors.As failed for %d", want)
		}
		wrapped := fmt.Errorf("wrap: %w", got)
		if want == ErrAgain && (!IsAgain(got) || !IsAgain(wrapped) || IsEOF(got)) {
			t.Error("IsAgain mismatch")
		}
		if want == ErrEOF && (!IsEOF(got) || !IsEOF(wrapped) || IsAgain(got)) {
			t.Error("IsEOF mismatch")
		}
	}
}
