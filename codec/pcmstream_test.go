package codec

import "bytes"

// pcmPicture is a keyframe to write as raw H.264 samples, so a test knows
// every sample a decoder must give, and sets what the stream says of its
// color, without an encoder.
type pcmPicture struct {
	mbw, mbh int // the coded size in macroblocks
	// w and h are the visible size, cropped at the right and bottom; 0 for
	// the coded size.
	w, h int
	// signal writes the VUI's video_signal_type with full; color writes
	// its color description too.
	signal, full bool
	color        *[3]uint8 // primaries, transfer, matrix
	// chroma422 makes a High 4:2:2 stream, which few hardware decoders take.
	chroma422 bool
	// quarters makes the picture's four quarters flat, for a view that
	// scales it.
	quarters bool
	seed     int
}

func (p pcmPicture) size() (w, h int) {
	w, h = p.w, p.h
	if w == 0 {
		w = p.mbw * 16
	}
	if h == 0 {
		h = p.mbh * 16
	}
	return w, h
}

// luma and chroma are the picture's samples, over every code value but 0,
// which PCM macroblocks may not hold.
func (p pcmPicture) luma(x, y int) byte {
	if p.quarters {
		return byte(40 + x/(p.mbw*8)*100 + y/(p.mbh*8)*60 + p.seed)
	}
	return byte(1 + (x*3+y*5+p.seed*17)%255)
}
func (p pcmPicture) chroma(c, x, y int) byte {
	if p.quarters {
		return byte(200 - x/(p.mbw*4)*60 - y/(p.mbh*4)*90 - c*20 - p.seed)
	}
	return byte(1 + (x*2+y*7+c*90+p.seed*29)%255)
}

// nv12 is the visible picture's planes with rows of the least stride.
func (p pcmPicture) nv12() (y, uv []byte) {
	w, h := p.size()
	for r := range h {
		for c := range w {
			y = append(y, p.luma(c, r))
		}
	}
	for r := range (h + 1) / 2 {
		for c := range (w + 1) / 2 {
			uv = append(uv, p.chroma(0, c, r), p.chroma(1, c, r))
		}
	}
	return y, uv
}

// unit is the picture's access unit in Annex B format: SPS, PPS and an IDR
// slice.
func (p pcmPicture) unit() []byte {
	var sps bitWriter
	if p.chroma422 {
		sps.u(8, 122)
		sps.u(8, 0)
	} else {
		sps.u(8, 66)
		sps.u(8, 0x40) // Constrained Baseline, which hardware takes
	}
	sps.u(8, 51)
	sps.ue(0)
	if p.chroma422 {
		sps.ue(2) // chroma_format_idc
		sps.ue(0)
		sps.ue(0)
		sps.u(2, 0)
	}
	sps.ue(0) // log2_max_frame_num_minus4
	sps.ue(2) // pic_order_cnt_type
	sps.ue(1) // max_num_ref_frames
	sps.u(1, 0)
	sps.ue(p.mbw - 1)
	sps.ue(p.mbh - 1)
	sps.u(2, 3) // frame_mbs_only_flag, direct_8x8_inference_flag
	w, h := p.size()
	if cw, ch := p.mbw*16-w, p.mbh*16-h; cw > 0 || ch > 0 {
		sps.u(1, 1)
		sps.ue(0)
		sps.ue(cw / 2)
		sps.ue(0)
		sps.ue(ch / 2)
	} else {
		sps.u(1, 0)
	}
	sps.u(1, 1) // vui_parameters_present_flag
	sps.u(2, 0) // aspect ratio, overscan
	if p.signal {
		sps.u(1, 1)
		sps.u(3, 5)
		sps.flag(p.full)
		sps.flag(p.color != nil)
		if p.color != nil {
			for _, v := range p.color {
				sps.u(8, int(v))
			}
		}
	} else {
		sps.u(1, 0)
	}
	sps.u(5, 0) // chroma location, timing, HRDs, pic_struct
	sps.u(1, 1) // bitstream_restriction_flag
	sps.u(1, 1)
	for _, v := range []int{0, 0, 10, 10, 0, 1} { // no reordering
		sps.ue(v)
	}
	sps.trail()

	var pps bitWriter
	pps.ue(0)
	pps.ue(0)
	pps.u(2, 0) // CAVLC
	pps.ue(0)
	pps.ue(0)
	pps.ue(0)
	pps.u(3, 0)
	pps.ue(0) // pic_init_qp_minus26, and the next two
	pps.ue(0)
	pps.ue(0)
	pps.u(3, 4) // deblocking_filter_control_present_flag
	pps.trail()

	var s bitWriter
	s.ue(0)
	s.ue(7) // I
	s.ue(0)
	s.u(4, 0)
	s.ue(p.seed & 1) // idr_pic_id
	s.u(2, 0)
	s.ue(0) // slice_qp_delta
	s.ue(1) // no deblocking
	for my := range p.mbh {
		for mx := range p.mbw {
			s.ue(25) // I_PCM
			s.align()
			for y := range 16 {
				for x := range 16 {
					s.b = append(s.b, p.luma(mx*16+x, my*16+y))
				}
			}
			rows := 8
			if p.chroma422 {
				rows = 16
			}
			for c := range 2 {
				for y := range rows {
					for x := range 8 {
						s.b = append(s.b, p.chroma(c, mx*8+x, my*rows+y))
					}
				}
			}
		}
	}
	s.trail()

	var out []byte
	for _, n := range []struct {
		header byte
		body   []byte
	}{{0x67, sps.b}, {0x68, pps.b}, {0x65, s.b}} {
		out = append(out, 0, 0, 0, 1, n.header)
		zeros := 0
		for _, b := range n.body {
			if zeros == 2 && b <= 3 {
				out = append(out, 3)
				zeros = 0
			}
			out = append(out, b)
			if zeros++; b != 0 {
				zeros = 0
			}
		}
	}
	return out
}

// bitWriter writes an H.264 RBSP.
type bitWriter struct {
	b []byte
	n int // bits used of the last byte, 0 for all
}

func (w *bitWriter) u(bits, v int) {
	for i := bits - 1; i >= 0; i-- {
		if w.n == 0 {
			w.b = append(w.b, 0)
		}
		w.b[len(w.b)-1] |= byte(v>>i&1) << (7 - w.n)
		w.n = (w.n + 1) % 8
	}
}

func (w *bitWriter) flag(v bool) {
	if v {
		w.u(1, 1)
	} else {
		w.u(1, 0)
	}
}

// ue writes an Exp-Golomb code; se(0) is written the same.
func (w *bitWriter) ue(v int) {
	n := 0
	for (v+1)>>(n+1) != 0 {
		n++
	}
	w.u(n, 0)
	w.u(n+1, v+1)
}

func (w *bitWriter) align() { w.n = 0 }

func (w *bitWriter) trail() {
	w.u(1, 1)
	w.align()
}

// rows packs h rows of n bytes of a plane with a stride.
func rows(p []byte, stride, n, h int) []byte {
	var b bytes.Buffer
	for r := range h {
		b.Write(p[r*stride : r*stride+n])
	}
	return b.Bytes()
}
