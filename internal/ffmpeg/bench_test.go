package ffmpeg

import (
	"encoding/binary"
	"testing"
)

func makeHDR1080p(w, h int) []byte {
	src := make([]byte, w*h*8)
	for y := range h {
		for x := range w {
			o := (y*w + x) * 8
			// Spread across dark, midtone, and bright highlights above knee.
			r := uint16(((x * 65535) / max(w-1, 1)))
			g := uint16(((y * 65535) / max(h-1, 1)))
			b := uint16((((x + y) * 32767) / max(w+h-2, 1)))
			binary.LittleEndian.PutUint16(src[o:], r)
			binary.LittleEndian.PutUint16(src[o+2:], g)
			binary.LittleEndian.PutUint16(src[o+4:], b)
			binary.LittleEndian.PutUint16(src[o+6:], 65535)
		}
	}
	return src
}

func BenchmarkToneMapRGBA64(b *testing.B) {
	const w, h = 1920, 1080
	src := makeHDR1080p(w, h)
	dst := make([]byte, w*h*4)
	cases := []struct {
		name      string
		trc       int32
		primaries int32
	}{
		{"PQ_BT2020_1080p", ColorTrcSMPTE2084, ColorPrimariesBT2020},
		{"HLG_BT2020_1080p", ColorTrcARIBSTDB67, ColorPrimariesBT2020},
		{"PQ_BT709_1080p", ColorTrcSMPTE2084, ColorPrimariesBT709},
		{"HLG_BT709_1080p", ColorTrcARIBSTDB67, ColorPrimariesBT709},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(w * h * 4))
			b.ReportAllocs()
			for b.Loop() {
				toneMapRGBA64(dst, w*4, src, w, h, tc.trc, tc.primaries)
			}
		})
	}
}

func BenchmarkCheckErrAgain(b *testing.B) {
	codeAgain := int32(ErrAgain)
	codeEOF := int32(ErrEOF)
	b.Run("EAGAIN", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			err := check(codeAgain)
			if !IsAgain(err) {
				b.Fatal("expected EAGAIN")
			}
		}
	})
	b.Run("EOF", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			err := check(codeEOF)
			if !IsEOF(err) {
				b.Fatal("expected EOF")
			}
		}
	})
}
