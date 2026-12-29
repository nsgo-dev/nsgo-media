package ffmpeg

import (
	"encoding/binary"
	"math"
	"runtime"
	"sync"
)

// Tone mapping parameters shared with the GPU shader in player/gpuview.go:
// ITU-R BT.2390 EETF from a 1000-nit mastering peak to 203-nit SDR white
// (ITU-R BT.2408), with BT.2020-to-BT.709 gamut conversion and sRGB OETF.
const (
	pqM1 = 2610.0 / 16384.0
	pqM2 = 2523.0 / 4096.0 * 128.0
	pqC1 = 3424.0 / 4096.0
	pqC2 = 2413.0 / 4096.0 * 32.0
	pqC3 = 2392.0 / 4096.0 * 32.0

	hlgA = 0.17883277
	hlgB = 0.28466892 // 1 - 4*a
	hlgC = 0.55991073 // 0.5 - a*ln(4*a)

	sdrWhiteNits      = 203.0
	hdrPeakNits       = 1000.0
	pqPeakNits        = 10000.0
	sdrWhiteNorm      = sdrWhiteNits / pqPeakNits // 0.0203
	hlgPeakNorm       = hdrPeakNits / pqPeakNits  // 0.1
	sdrWhiteScale     = pqPeakNits / sdrWhiteNits // 49.26108...
	sdrWhiteScale4095 = float32(sdrWhiteScale * 4095.0)
)

type hlgScaleEntry struct {
	s0, ds float32
}

type toneMapJob struct {
	dst    []byte
	stride int
	src    []byte
	w      int
	hlg    bool
	bt2020 bool
	wg     sync.WaitGroup
}

var (
	tmOnce           sync.Once
	toneMapJobPool   = sync.Pool{New: func() any { return new(toneMapJob) }}
	pqEOTFLUT        [4096]float32       // 12-bit PQ code -> linear [0, 1] (1.0 = 10000 nits)
	pqScaleLUT       [4096]float32       // 12-bit max PQ code -> scale from linear [0, 1] to SDR linear [0, 1]
	pqScale4095LUT   [4096]float32       // pqScaleLUT[i] * 4095.0 for fused LUT indexing
	hlgInvLUT        [4096]float32       // 12-bit HLG code -> scene linear [0, 1]
	hlgOOTFLUT       [4096]float32       // 12-bit scene luma -> y^0.2 * 0.1 (1000-nit ref display in 10000-nit units)
	hlgScaleLUT      [4097]float32       // linear m in [bt2390KneeL, hlgPeakNorm] -> bt2390Linear(m)/m
	hlgScaleStep4095 [4096]hlgScaleEntry // packed (s0*4095, (s1-s0)*4095) for single-load linear interpolation
	hlgPeakScale4095 float32
	srgbOETFLUT      [4096]uint8  // 12-bit SDR linear [0, 1] -> 8-bit sRGB
	srgbClampedLUT   [16384]uint8 // offset +4096: [0..4095]=0, [4096..8191]=srgbOETFLUT, [8192..16383]=255
	hlgScaleInvSpan  float32

	bt2390PQMax  float64
	bt2390MaxLum float64
	bt2390KS     float64
	bt2390KneeL  float32 // linear [0, 1] below which BT.2390 is identity
)

func pqEOTF(v float64) float64 {
	if v <= 0 {
		return 0
	}
	if v >= 1 {
		return 1
	}
	p := math.Pow(v, 1.0/pqM2)
	num := math.Max(p-pqC1, 0)
	den := math.Max(pqC2-pqC3*p, 1e-6)
	return math.Pow(num/den, 1.0/pqM1)
}

func pqOETF(l float64) float64 {
	if l <= 0 {
		return 0
	}
	if l >= 1 {
		return 1
	}
	lm := math.Pow(l, pqM1)
	return math.Pow((pqC1+pqC2*lm)/(1+pqC3*lm), pqM2)
}

func hlgInvOETF(v float64) float64 {
	if v <= 0 {
		return 0
	}
	if v <= 0.5 {
		return v * v / 3.0
	}
	return (math.Exp((v-hlgC)/hlgA) + hlgB) / 12.0
}

func srgbOETF(c float64) float64 {
	if c <= 0 {
		return 0
	}
	if c >= 1 {
		return 1
	}
	if c <= 0.0031308 {
		return 12.92 * c
	}
	return 1.055*math.Pow(c, 1.0/2.4) - 0.055
}

// bt2390Linear maps a linear peak luminance l (1.0 = 10000 nits) to SDR
// linear [0, 1] (1.0 = 203 nits) using the ITU-R BT.2390 EETF.
func bt2390Linear(l float64) float64 {
	if l <= 0 {
		return 0
	}
	e1 := pqOETF(l) / bt2390PQMax
	if e1 > 1 {
		e1 = 1
	}
	e2 := e1
	if e1 > bt2390KS {
		t := (e1 - bt2390KS) / (1.0 - bt2390KS)
		t2 := t * t
		t3 := t2 * t
		e2 = (2*t3-3*t2+1)*bt2390KS + (t3-2*t2+t)*(1-bt2390KS) + (-2*t3+3*t2)*bt2390MaxLum
	}
	return pqEOTF(e2*bt2390PQMax) * sdrWhiteScale
}

func initToneMap() {
	tmOnce.Do(func() {
		bt2390PQMax = pqOETF(hlgPeakNorm)
		bt2390MaxLum = pqOETF(sdrWhiteNorm) / bt2390PQMax
		bt2390KS = 1.5*bt2390MaxLum - 0.5
		bt2390KneeL = float32(pqEOTF(bt2390KS * bt2390PQMax))
		hlgSpan := hlgPeakNorm - float64(bt2390KneeL)
		hlgScaleInvSpan = float32(4096.0 / hlgSpan)
		for i := range 4097 {
			m := float64(bt2390KneeL) + hlgSpan*float64(i)/4096.0
			hlgScaleLUT[i] = float32(bt2390Linear(m) / m)
		}
		for i := range 4096 {
			hlgScaleStep4095[i] = hlgScaleEntry{
				s0: hlgScaleLUT[i] * 4095.0,
				ds: (hlgScaleLUT[i+1] - hlgScaleLUT[i]) * 4095.0,
			}
		}
		hlgPeakScale4095 = hlgScaleLUT[4096] * 4095.0

		for i := range 4096 {
			v := float64(i) / 4095.0
			l := pqEOTF(v)
			pqEOTFLUT[i] = float32(l)
			if l > 0 {
				sc := bt2390Linear(l) / l
				pqScaleLUT[i] = float32(sc)
				pqScale4095LUT[i] = float32(sc * 4095.0)
			}
			hlgInvLUT[i] = float32(hlgInvOETF(v))
			if i > 0 {
				hlgOOTFLUT[i] = float32(math.Pow(v, 0.2) * hlgPeakNorm)
			}
			s := uint8(math.Round(srgbOETF(v) * 255.0))
			srgbOETFLUT[i] = s
			srgbClampedLUT[4096+i] = s
		}
		for i := 8192; i < len(srgbClampedLUT); i++ {
			srgbClampedLUT[i] = 255
		}
	})
}

func toSRGB8(c float32) uint8 {
	if c <= 0 {
		return 0
	}
	if c >= 1 {
		return 255
	}
	return srgbOETFLUT[uint32(c*4095.0+0.5)&0xfff]
}

func hlgScale(m float32) float32 {
	if m <= bt2390KneeL {
		return sdrWhiteScale
	}
	if m >= hlgPeakNorm {
		return hlgScaleLUT[4096]
	}
	t := (m - bt2390KneeL) * hlgScaleInvSpan
	idx := uint32(t)
	if idx >= 4096 {
		return hlgScaleLUT[4096]
	}
	frac := t - float32(idx)
	s0 := hlgScaleLUT[idx]
	return s0 + frac*(hlgScaleLUT[idx+1]-s0)
}

func runToneMapWorker(j *toneMapJob, y0, y1 int) {
	toneMapRows(j.dst, j.stride, j.src, j.w, y0, y1, j.hlg, j.bt2020)
	j.wg.Done()
}

// toneMapRGBA64 tone-maps w×h RGBA64LE HDR pixels (from swscale) into
// 8-bit sRGB RGBA in dst (with row stride bytes).
func toneMapRGBA64(dst []byte, stride int, src []byte, w, h int, trc, primaries int32) {
	if w <= 0 || h <= 0 {
		return
	}
	initToneMap()
	bt2020 := primaries == ColorPrimariesBT2020 || primaries == ColorPrimariesUnspecified
	hlg := trc == ColorTrcARIBSTDB67

	workers := 1
	if w*h >= 65536 && h >= 64 {
		workers = min(runtime.GOMAXPROCS(0), 12, h/16)
	}
	if workers <= 1 {
		toneMapRows(dst, stride, src, w, 0, h, hlg, bt2020)
		return
	}
	j := toneMapJobPool.Get().(*toneMapJob)
	j.dst, j.stride, j.src, j.w, j.hlg, j.bt2020 = dst, stride, src, w, hlg, bt2020
	rowsPer := (h + workers - 1) / workers
	for i := 0; i < workers-1; i++ {
		y0 := i * rowsPer
		y1 := min(y0+rowsPer, h)
		if y0 >= y1 {
			break
		}
		j.wg.Add(1)
		go runToneMapWorker(j, y0, y1)
	}
	if y0 := (workers - 1) * rowsPer; y0 < h {
		toneMapRows(dst, stride, src, w, y0, h, hlg, bt2020)
	}
	j.wg.Wait()
	j.dst, j.src = nil, nil
	toneMapJobPool.Put(j)
}

func toneMapRows(dst []byte, stride int, src []byte, w, y0, y1 int, hlg, bt2020 bool) {
	rowSrcBytes := w * 8
	rowDstBytes := w * 4
	pairSrcLimit := rowSrcBytes &^ 15
	srgbClamped := &srgbClampedLUT
	srgbPos := (*[8192]uint8)(srgbClampedLUT[4096 : 4096+8192])
	le := binary.LittleEndian
	switch {
	case !hlg && bt2020:
		pqEOTF := &pqEOTFLUT
		pqScale := &pqScale4095LUT
		for y := y0; y < y1; y++ {
			drow := dst[y*stride : y*stride+rowDstBytes]
			srow := src[y*rowSrcBytes : (y+1)*rowSrcBytes]
			_ = srow[rowSrcBytes-1]
			_ = drow[rowDstBytes-1]
			sOff, dOff := 0, 0
			for ; sOff < pairSrcLimit; sOff, dOff = sOff+16, dOff+8 {
				p0 := le.Uint64(srow[sOff:])
				p1 := le.Uint64(srow[sOff+8:])
				ri0 := (p0 >> 4) & 0xfff
				gi0 := (p0 >> 20) & 0xfff
				bi0 := (p0 >> 36) & 0xfff
				sc0 := pqScale[max(ri0, max(gi0, bi0))&0xfff]
				r0 := pqEOTF[ri0] * sc0
				g0 := pqEOTF[gi0] * sc0
				b0 := pqEOTF[bi0] * sc0
				r70 := 1.6604910*r0 - 0.5876411*g0 - 0.0728499*b0
				g70 := -0.1245505*r0 + 1.1328999*g0 - 0.0083494*b0
				b70 := -0.0181508*r0 - 0.1005789*g0 + 1.1187297*b0
				px0 := uint64(srgbClamped[(int32(r70+0.5)+4096)&0x3fff]) |
					uint64(srgbClamped[(int32(g70+0.5)+4096)&0x3fff])<<8 |
					uint64(srgbClamped[(int32(b70+0.5)+4096)&0x3fff])<<16 |
					0xff000000

				ri1 := (p1 >> 4) & 0xfff
				gi1 := (p1 >> 20) & 0xfff
				bi1 := (p1 >> 36) & 0xfff
				sc1 := pqScale[max(ri1, max(gi1, bi1))&0xfff]
				r1 := pqEOTF[ri1] * sc1
				g1 := pqEOTF[gi1] * sc1
				b1 := pqEOTF[bi1] * sc1
				r71 := 1.6604910*r1 - 0.5876411*g1 - 0.0728499*b1
				g71 := -0.1245505*r1 + 1.1328999*g1 - 0.0083494*b1
				b71 := -0.0181508*r1 - 0.1005789*g1 + 1.1187297*b1
				px1 := uint64(srgbClamped[(int32(r71+0.5)+4096)&0x3fff]) |
					uint64(srgbClamped[(int32(g71+0.5)+4096)&0x3fff])<<8 |
					uint64(srgbClamped[(int32(b71+0.5)+4096)&0x3fff])<<16 |
					0xff000000

				le.PutUint64(drow[dOff:], px0|px1<<32)
			}
			if sOff < rowSrcBytes {
				p := le.Uint64(srow[sOff:])
				ri := (p >> 4) & 0xfff
				gi := (p >> 20) & 0xfff
				bi := (p >> 36) & 0xfff
				scale := pqScale[max(ri, max(gi, bi))&0xfff]
				r := pqEOTF[ri] * scale
				g := pqEOTF[gi] * scale
				b := pqEOTF[bi] * scale
				r7 := 1.6604910*r - 0.5876411*g - 0.0728499*b
				g7 := -0.1245505*r + 1.1328999*g - 0.0083494*b
				b7 := -0.0181508*r - 0.1005789*g + 1.1187297*b
				r8 := uint32(srgbClamped[(int32(r7+0.5)+4096)&0x3fff])
				g8 := uint32(srgbClamped[(int32(g7+0.5)+4096)&0x3fff])
				b8 := uint32(srgbClamped[(int32(b7+0.5)+4096)&0x3fff])
				le.PutUint32(drow[dOff:], r8|g8<<8|b8<<16|0xff000000)
			}
		}
	case !hlg:
		pqEOTF := &pqEOTFLUT
		pqScale := &pqScale4095LUT
		for y := y0; y < y1; y++ {
			drow := dst[y*stride : y*stride+rowDstBytes]
			srow := src[y*rowSrcBytes : (y+1)*rowSrcBytes]
			_ = srow[rowSrcBytes-1]
			_ = drow[rowDstBytes-1]
			sOff, dOff := 0, 0
			for ; sOff < pairSrcLimit; sOff, dOff = sOff+16, dOff+8 {
				p0 := le.Uint64(srow[sOff:])
				p1 := le.Uint64(srow[sOff+8:])
				ri0 := (p0 >> 4) & 0xfff
				gi0 := (p0 >> 20) & 0xfff
				bi0 := (p0 >> 36) & 0xfff
				sc0 := pqScale[max(ri0, max(gi0, bi0))&0xfff]
				px0 := uint64(srgbPos[int32(pqEOTF[ri0]*sc0+0.5)&0x1fff]) |
					uint64(srgbPos[int32(pqEOTF[gi0]*sc0+0.5)&0x1fff])<<8 |
					uint64(srgbPos[int32(pqEOTF[bi0]*sc0+0.5)&0x1fff])<<16 |
					0xff000000

				ri1 := (p1 >> 4) & 0xfff
				gi1 := (p1 >> 20) & 0xfff
				bi1 := (p1 >> 36) & 0xfff
				sc1 := pqScale[max(ri1, max(gi1, bi1))&0xfff]
				px1 := uint64(srgbPos[int32(pqEOTF[ri1]*sc1+0.5)&0x1fff]) |
					uint64(srgbPos[int32(pqEOTF[gi1]*sc1+0.5)&0x1fff])<<8 |
					uint64(srgbPos[int32(pqEOTF[bi1]*sc1+0.5)&0x1fff])<<16 |
					0xff000000

				le.PutUint64(drow[dOff:], px0|px1<<32)
			}
			if sOff < rowSrcBytes {
				p := le.Uint64(srow[sOff:])
				ri := (p >> 4) & 0xfff
				gi := (p >> 20) & 0xfff
				bi := (p >> 36) & 0xfff
				scale := pqScale[max(ri, max(gi, bi))&0xfff]
				r8 := uint32(srgbPos[int32(pqEOTF[ri]*scale+0.5)&0x1fff])
				g8 := uint32(srgbPos[int32(pqEOTF[gi]*scale+0.5)&0x1fff])
				b8 := uint32(srgbPos[int32(pqEOTF[bi]*scale+0.5)&0x1fff])
				le.PutUint32(drow[dOff:], r8|g8<<8|b8<<16|0xff000000)
			}
		}
	case bt2020:
		hlgInv := &hlgInvLUT
		hlgOOTF := &hlgOOTFLUT
		scaleStep := &hlgScaleStep4095
		knee := bt2390KneeL
		invSpan := hlgScaleInvSpan
		peakScale := hlgPeakScale4095
		for y := y0; y < y1; y++ {
			drow := dst[y*stride : y*stride+rowDstBytes]
			srow := src[y*rowSrcBytes : (y+1)*rowSrcBytes]
			_ = srow[rowSrcBytes-1]
			_ = drow[rowDstBytes-1]
			sOff, dOff := 0, 0
			for ; sOff < pairSrcLimit; sOff, dOff = sOff+16, dOff+8 {
				p0 := le.Uint64(srow[sOff:])
				p1 := le.Uint64(srow[sOff+8:])

				ri0 := (p0 >> 4) & 0xfff
				gi0 := (p0 >> 20) & 0xfff
				bi0 := (p0 >> 36) & 0xfff
				var px0 uint64
				if (ri0 | gi0 | bi0) == 0 {
					px0 = 0xff000000
				} else {
					r, g, b := hlgInv[ri0], hlgInv[gi0], hlgInv[bi0]
					ys := 1075.7565*r + 2776.410*g + 242.8335*b + 0.5
					ootf := hlgOOTF[min(int32(ys), 4095)&0xfff]
					m := max(r, max(g, b)) * ootf
					var scale float32
					if m <= knee {
						scale = sdrWhiteScale4095
					} else if m >= hlgPeakNorm {
						scale = peakScale
					} else {
						t := (m - knee) * invSpan
						idx := int32(t)
						if idx >= 4096 {
							scale = peakScale
						} else {
							e := scaleStep[idx&0xfff]
							scale = e.s0 + (t-float32(idx))*e.ds
						}
					}
					k := ootf * scale
					r *= k
					g *= k
					b *= k
					r7 := 1.6604910*r - 0.5876411*g - 0.0728499*b
					g7 := -0.1245505*r + 1.1328999*g - 0.0083494*b
					b7 := -0.0181508*r - 0.1005789*g + 1.1187297*b
					px0 = uint64(srgbClamped[(int32(r7+0.5)+4096)&0x3fff]) |
						uint64(srgbClamped[(int32(g7+0.5)+4096)&0x3fff])<<8 |
						uint64(srgbClamped[(int32(b7+0.5)+4096)&0x3fff])<<16 |
						0xff000000
				}

				ri1 := (p1 >> 4) & 0xfff
				gi1 := (p1 >> 20) & 0xfff
				bi1 := (p1 >> 36) & 0xfff
				var px1 uint64
				if (ri1 | gi1 | bi1) == 0 {
					px1 = 0xff000000
				} else {
					r, g, b := hlgInv[ri1], hlgInv[gi1], hlgInv[bi1]
					ys := 1075.7565*r + 2776.410*g + 242.8335*b + 0.5
					ootf := hlgOOTF[min(int32(ys), 4095)&0xfff]
					m := max(r, max(g, b)) * ootf
					var scale float32
					if m <= knee {
						scale = sdrWhiteScale4095
					} else if m >= hlgPeakNorm {
						scale = peakScale
					} else {
						t := (m - knee) * invSpan
						idx := int32(t)
						if idx >= 4096 {
							scale = peakScale
						} else {
							e := scaleStep[idx&0xfff]
							scale = e.s0 + (t-float32(idx))*e.ds
						}
					}
					k := ootf * scale
					r *= k
					g *= k
					b *= k
					r7 := 1.6604910*r - 0.5876411*g - 0.0728499*b
					g7 := -0.1245505*r + 1.1328999*g - 0.0083494*b
					b7 := -0.0181508*r - 0.1005789*g + 1.1187297*b
					px1 = uint64(srgbClamped[(int32(r7+0.5)+4096)&0x3fff]) |
						uint64(srgbClamped[(int32(g7+0.5)+4096)&0x3fff])<<8 |
						uint64(srgbClamped[(int32(b7+0.5)+4096)&0x3fff])<<16 |
						0xff000000
				}

				le.PutUint64(drow[dOff:], px0|px1<<32)
			}
			if sOff < rowSrcBytes {
				p := le.Uint64(srow[sOff:])
				ri := (p >> 4) & 0xfff
				gi := (p >> 20) & 0xfff
				bi := (p >> 36) & 0xfff
				if (ri | gi | bi) == 0 {
					le.PutUint32(drow[dOff:], 0xff000000)
					continue
				}
				r, g, b := hlgInv[ri], hlgInv[gi], hlgInv[bi]
				ys := 1075.7565*r + 2776.410*g + 242.8335*b + 0.5
				ootf := hlgOOTF[min(int32(ys), 4095)&0xfff]
				m := max(r, max(g, b)) * ootf
				var scale float32
				if m <= knee {
					scale = sdrWhiteScale4095
				} else if m >= hlgPeakNorm {
					scale = peakScale
				} else {
					t := (m - knee) * invSpan
					idx := int32(t)
					if idx >= 4096 {
						scale = peakScale
					} else {
						e := scaleStep[idx&0xfff]
						scale = e.s0 + (t-float32(idx))*e.ds
					}
				}
				k := ootf * scale
				r *= k
				g *= k
				b *= k
				r7 := 1.6604910*r - 0.5876411*g - 0.0728499*b
				g7 := -0.1245505*r + 1.1328999*g - 0.0083494*b
				b7 := -0.0181508*r - 0.1005789*g + 1.1187297*b
				r8 := uint32(srgbClamped[(int32(r7+0.5)+4096)&0x3fff])
				g8 := uint32(srgbClamped[(int32(g7+0.5)+4096)&0x3fff])
				b8 := uint32(srgbClamped[(int32(b7+0.5)+4096)&0x3fff])
				le.PutUint32(drow[dOff:], r8|g8<<8|b8<<16|0xff000000)
			}
		}
	default:
		hlgInv := &hlgInvLUT
		hlgOOTF := &hlgOOTFLUT
		scaleStep := &hlgScaleStep4095
		knee := bt2390KneeL
		invSpan := hlgScaleInvSpan
		peakScale := hlgPeakScale4095
		for y := y0; y < y1; y++ {
			drow := dst[y*stride : y*stride+rowDstBytes]
			srow := src[y*rowSrcBytes : (y+1)*rowSrcBytes]
			_ = srow[rowSrcBytes-1]
			_ = drow[rowDstBytes-1]
			sOff, dOff := 0, 0
			for ; sOff < pairSrcLimit; sOff, dOff = sOff+16, dOff+8 {
				p0 := le.Uint64(srow[sOff:])
				p1 := le.Uint64(srow[sOff+8:])

				ri0 := (p0 >> 4) & 0xfff
				gi0 := (p0 >> 20) & 0xfff
				bi0 := (p0 >> 36) & 0xfff
				var px0 uint64
				if (ri0 | gi0 | bi0) == 0 {
					px0 = 0xff000000
				} else {
					r, g, b := hlgInv[ri0], hlgInv[gi0], hlgInv[bi0]
					ys := 1075.7565*r + 2776.410*g + 242.8335*b + 0.5
					ootf := hlgOOTF[min(int32(ys), 4095)&0xfff]
					m := max(r, max(g, b)) * ootf
					var scale float32
					if m <= knee {
						scale = sdrWhiteScale4095
					} else if m >= hlgPeakNorm {
						scale = peakScale
					} else {
						t := (m - knee) * invSpan
						idx := int32(t)
						if idx >= 4096 {
							scale = peakScale
						} else {
							e := scaleStep[idx&0xfff]
							scale = e.s0 + (t-float32(idx))*e.ds
						}
					}
					k := ootf * scale
					px0 = uint64(srgbPos[int32(r*k+0.5)&0x1fff]) |
						uint64(srgbPos[int32(g*k+0.5)&0x1fff])<<8 |
						uint64(srgbPos[int32(b*k+0.5)&0x1fff])<<16 |
						0xff000000
				}

				ri1 := (p1 >> 4) & 0xfff
				gi1 := (p1 >> 20) & 0xfff
				bi1 := (p1 >> 36) & 0xfff
				var px1 uint64
				if (ri1 | gi1 | bi1) == 0 {
					px1 = 0xff000000
				} else {
					r, g, b := hlgInv[ri1], hlgInv[gi1], hlgInv[bi1]
					ys := 1075.7565*r + 2776.410*g + 242.8335*b + 0.5
					ootf := hlgOOTF[min(int32(ys), 4095)&0xfff]
					m := max(r, max(g, b)) * ootf
					var scale float32
					if m <= knee {
						scale = sdrWhiteScale4095
					} else if m >= hlgPeakNorm {
						scale = peakScale
					} else {
						t := (m - knee) * invSpan
						idx := int32(t)
						if idx >= 4096 {
							scale = peakScale
						} else {
							e := scaleStep[idx&0xfff]
							scale = e.s0 + (t-float32(idx))*e.ds
						}
					}
					k := ootf * scale
					px1 = uint64(srgbPos[int32(r*k+0.5)&0x1fff]) |
						uint64(srgbPos[int32(g*k+0.5)&0x1fff])<<8 |
						uint64(srgbPos[int32(b*k+0.5)&0x1fff])<<16 |
						0xff000000
				}

				le.PutUint64(drow[dOff:], px0|px1<<32)
			}
			if sOff < rowSrcBytes {
				p := le.Uint64(srow[sOff:])
				ri := (p >> 4) & 0xfff
				gi := (p >> 20) & 0xfff
				bi := (p >> 36) & 0xfff
				if (ri | gi | bi) == 0 {
					le.PutUint32(drow[dOff:], 0xff000000)
					continue
				}
				r, g, b := hlgInv[ri], hlgInv[gi], hlgInv[bi]
				ys := 1075.7565*r + 2776.410*g + 242.8335*b + 0.5
				ootf := hlgOOTF[min(int32(ys), 4095)&0xfff]
				m := max(r, max(g, b)) * ootf
				var scale float32
				if m <= knee {
					scale = sdrWhiteScale4095
				} else if m >= hlgPeakNorm {
					scale = peakScale
				} else {
					t := (m - knee) * invSpan
					idx := int32(t)
					if idx >= 4096 {
						scale = peakScale
					} else {
						e := scaleStep[idx&0xfff]
						scale = e.s0 + (t-float32(idx))*e.ds
					}
				}
				k := ootf * scale
				r8 := uint32(srgbPos[int32(r*k+0.5)&0x1fff])
				g8 := uint32(srgbPos[int32(g*k+0.5)&0x1fff])
				b8 := uint32(srgbPos[int32(b*k+0.5)&0x1fff])
				le.PutUint32(drow[dOff:], r8|g8<<8|b8<<16|0xff000000)
			}
		}
	}
}
