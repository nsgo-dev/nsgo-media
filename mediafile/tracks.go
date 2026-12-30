package mediafile

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"math"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// encoder is what the tracks drive of an FFmpeg encoder.
type encoder interface {
	Send(*ffmpeg.Frame) error
	Receive(*ffmpeg.Packet) error
}

// send gives enc f (nil drains it) and muxes the packets it gives out
// into stream, those without a duration lasting dur when it is not 0.
func send(m *ffmpeg.Muxer, enc encoder, stream int, pkt *ffmpeg.Packet, f *ffmpeg.Frame, dur int64) error {
	for {
		err := enc.Send(f)
		if err == nil {
			break
		}
		if !ffmpeg.IsAgain(err) {
			return err
		}
		// The encoder gives out packets before it takes more.
		if err := receive(m, enc, stream, pkt, dur); err != nil {
			return err
		}
	}
	return receive(m, enc, stream, pkt, dur)
}

func receive(m *ffmpeg.Muxer, enc encoder, stream int, pkt *ffmpeg.Packet, dur int64) error {
	for {
		err := enc.Receive(pkt)
		if ffmpeg.IsAgain(err) || ffmpeg.IsEOF(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if pkt.DurationTS() == 0 {
			// Frame-threaded encoders, as ProRes', give none, and MOV's
			// last sample would last nothing.
			pkt.SetDuration(dur)
		}
		if err := m.Write(stream, pkt); err != nil {
			pkt.Unref()
			return err
		}
	}
}

// videoTrack converts frames to the encoder's pixel format and encodes them.
type videoTrack struct {
	spec       videoSpec
	enc        *ffmpeg.Encoder
	stream     int
	frame, src *ffmpeg.Frame
	yuv        *ffmpeg.Frame // wraps NV12 frames, tagged BT.709's limited range
	pkt        *ffmpeg.Packet
	scaler     ffmpeg.Scaler
	formats    map[PixelFormat]int32 // FFmpeg's pixel format for each Frame's
	w, h       int
	alpha      bool
	buf        []byte // frames converted to the alpha the encoder takes
	tb         ffmpeg.Rational
	step       int64 // one frame at the stream's rate, in tb
	last       int64 // the last frame's timestamp, -1 before the first
}

// frameTimeBase is the unit of a video track's timestamps at the frame rate num/den, and step the units one frame lasts: a whole number of them, so frames at the rate keep exact times, and the finest such unit not finer than 1/90000 s, so frames given their own times keep them.
func frameTimeBase(num, den int) (tb ffmpeg.Rational, step int64) {
	a, b := num, den
	for b != 0 {
		a, b = b, a%b
	}
	num, den = num/a, den/a
	per := max(1, 90000/num)
	return ffmpeg.Rational{Num: 1, Den: int32(num * per)}, int64(den) * int64(per)
}

func newVideoTrack(m *ffmpeg.Muxer, v VideoStream) (*videoTrack, error) {
	den := v.RateDen
	if den == 0 {
		den = 1
	}
	rate := ffmpeg.Rational{Num: int32(v.RateNum), Den: int32(den)}
	tb, step := frameTimeBase(v.RateNum, den)
	q := v.Quality
	if q == 0 {
		q = 80
	}
	specs := videoEncoders(v.Codec, v.Alpha)
	if v.Encoder != "" {
		specs = slices.DeleteFunc(specs, func(s videoSpec) bool { return s.name != v.Encoder })
		if len(specs) == 0 {
			return nil, fmt.Errorf("%w for %s: %s is not one of its encoders on this platform", ErrNoEncoder, v.Codec, v.Encoder)
		}
	}
	t := &videoTrack{w: v.Width, h: v.Height, alpha: v.Alpha, tb: tb, step: step, last: -1}
	var errs []string
	for _, s := range specs {
		if !ffmpeg.HasEncoder(s.name) {
			errs = append(errs, s.name+": not in the libraries")
			continue
		}
		enc, err := s.open(v, rate, q, m.GlobalHeader())
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", s.name, err))
			continue
		}
		t.spec, t.enc = s, enc
		break
	}
	if t.enc == nil {
		return nil, fmt.Errorf("%w for %s: %s", ErrNoEncoder, v.Codec, strings.Join(errs, "; "))
	}
	var err error
	if t.stream, err = m.AddStream(t.enc, t.spec.tag); err != nil {
		t.close()
		return nil, err
	}
	t.frame, t.src, t.yuv, t.pkt = ffmpeg.NewFrame(), ffmpeg.NewFrame(), ffmpeg.NewFrame(), ffmpeg.NewPacket()
	if t.frame == nil || t.src == nil || t.yuv == nil || t.pkt == nil {
		t.close()
		return nil, errors.New("mediafile: out of memory")
	}
	if err := t.frame.AllocBuffer(v.Width, v.Height, ffmpeg.PixelFormat(t.spec.pixFmt)); err != nil {
		t.close()
		return nil, err
	}
	t.frame.SetColor(ffmpeg.ColorSpaceBT709, false)
	t.yuv.SetColor(ffmpeg.ColorSpaceBT709, false)
	t.formats = map[PixelFormat]int32{
		BGRA: ffmpeg.PixelFormat("bgra"),
		BGRX: ffmpeg.PixelFormat("bgr0"),
		RGBA: ffmpeg.PixelFormat("rgba"),
		NV12: ffmpeg.PixelFormat("nv12"),
	}
	return t, nil
}

// next is the timestamp one frame at the stream's rate after the last frame's, 0 for the first frame.
func (t *videoTrack) next() int64 {
	if t.last < 0 {
		return 0
	}
	return t.last + t.step
}

// at is the timestamp of a frame showing at d, rounded to the nearest unit, which must come after the last frame's.
func (t *videoTrack) at(d time.Duration) (int64, error) {
	if d < 0 {
		return 0, fmt.Errorf("mediafile: a frame at %v, before the file's start", d)
	}
	pts := int64(math.Round(d.Seconds() * float64(t.tb.Den) / float64(t.tb.Num)))
	if pts <= t.last {
		return 0, fmt.Errorf("mediafile: a frame at %v is not after the last one, at %v", d, t.tb.Duration(t.last))
	}
	return pts, nil
}

// open opens s for v's track at rate and quality q, the parameter sets in the extradata when globalHeader is set.
func (s videoSpec) open(v VideoStream, rate ffmpeg.Rational, q int, globalHeader bool) (*ffmpeg.Encoder, error) {
	fps := rate.Float()
	tb, _ := frameTimeBase(int(rate.Num), int(rate.Den))
	bitrate := int64(v.Bitrate)
	if bitrate == 0 && s.constQ == nil {
		bitrate = estimateBitrate(v.Codec, q, v.Width, v.Height, fps)
	}
	opts, gq, br := s.encoderOptions(q, bitrate)
	cfg := ffmpeg.EncoderConfig{
		Name: s.name, HWDevice: s.hwDevice, HWFormat: s.hwFormat, PixFmt: s.pixFmt,
		Width: v.Width, Height: v.Height, Rate: rate, TimeBase: tb, BitRate: br, Quality: gq,
		GOPSize: max(1, int(math.Round(2*fps))), ColorSpace: ffmpeg.ColorSpaceBT709,
		File: true, BFrames: s.bFrames, GlobalHeader: globalHeader, Options: opts,
	}
	enc, err := ffmpeg.NewEncoder(cfg)
	if err != nil || !s.probe {
		return enc, err
	}
	// The probe frame went into this encoder, so the file gets a fresh one.
	err = probeFrame(enc, v.Width, v.Height, ffmpeg.PixelFormat(s.pixFmt))
	enc.Close()
	if err != nil {
		return nil, fmt.Errorf("the first frame failed: %w", err)
	}
	return ffmpeg.NewEncoder(cfg)
}

// probeFrame encodes a frame of w×h in pixFmt with enc, failing when the encoder refuses it. A packet need not come out yet, as the frame may stay in a lookahead.
func probeFrame(enc *ffmpeg.Encoder, w, h int, pixFmt int32) error {
	f, pkt := ffmpeg.NewFrame(), ffmpeg.NewPacket()
	if f != nil {
		defer f.Free()
	}
	if pkt != nil {
		defer pkt.Free()
	}
	if f == nil || pkt == nil {
		return errors.New("mediafile: out of memory")
	}
	if err := f.AllocBuffer(w, h, pixFmt); err != nil {
		return err
	}
	f.SetPTS(0)
	if err := enc.Send(f); err != nil && !ffmpeg.IsAgain(err) {
		return err
	}
	// Encoders built on receive_packet, as Media Foundation's, take the frame in only here.
	if err := enc.Receive(pkt); err != nil && !ffmpeg.IsAgain(err) {
		return err
	}
	pkt.Unref()
	return nil
}

// write encodes img with the timestamp pts, lasting one frame at the stream's rate unless a later frame comes sooner.
func (t *videoTrack) write(m *ffmpeg.Muxer, img image.Image, pts int64) error {
	pix, stride, err := t.pixels(img)
	if err != nil {
		return err
	}
	t.src.SetGeometry(t.w, t.h, t.formats[RGBA])
	t.src.SetPlane(0, unsafe.Pointer(&pix[0]), stride)
	err = t.encode(m, t.src, pts)
	t.src.SetPlane(0, nil, 0)
	runtime.KeepAlive(pix)
	return err
}

// writeFrame encodes f's pixels where they are, with the timestamp pts, through swscale alone but for unpremultiplying BGRA and RGBA into a track with alpha.
func (t *videoTrack) writeFrame(m *ffmpeg.Muxer, f Frame, pts int64) error {
	if f.Width != t.w || f.Height != t.h {
		return fmt.Errorf("mediafile: a frame of %dx%d in a %dx%d video", f.Width, f.Height, t.w, t.h)
	}
	switch f.Format {
	case BGRA, BGRX, RGBA:
		stride := f.Stride
		if stride == 0 {
			stride = t.w * 4
		}
		if !fits(len(f.Data), stride, t.h, t.w*4) {
			return fmt.Errorf("mediafile: a %s frame of %d bytes with rows of %d; a %dx%d frame needs rows of at least %d bytes", f.Format, len(f.Data), stride, t.w, t.h, t.w*4)
		}
		pix := f.Data
		if t.alpha && f.Format != BGRX {
			pix, stride = t.convert(pix, stride, unpremultiply), t.w*4
		}
		t.src.SetGeometry(t.w, t.h, t.formats[f.Format])
		t.src.SetPlane(0, unsafe.Pointer(&pix[0]), stride)
		err := t.encode(m, t.src, pts)
		t.src.SetPlane(0, nil, 0)
		runtime.KeepAlive(pix)
		return err
	case NV12:
		stride, uv, uvStride := f.Stride, f.UV, f.UVStride
		if stride == 0 {
			stride = t.w
		}
		if uvStride == 0 {
			uvStride = stride
		}
		if uv == nil && fits(len(f.Data), stride, t.h, t.w) && len(f.Data)/stride >= t.h {
			uv = f.Data[stride*t.h:]
		}
		if !fits(len(f.Data), stride, t.h, t.w) || !fits(len(uv), uvStride, t.h/2, t.w) {
			return fmt.Errorf("mediafile: an NV12 frame of %d and %d bytes with rows of %d and %d is too small for %dx%d", len(f.Data), len(uv), stride, uvStride, t.w, t.h)
		}
		if t.spec.pixFmt == "nv12" {
			if err := t.frame.MakeWritable(); err != nil {
				return err
			}
			copyPlane(t.frame, 0, f.Data, stride, t.w, t.h)
			copyPlane(t.frame, 1, uv, uvStride, t.w, t.h/2)
			t.frame.SetPTS(pts)
			t.frame.SetDuration(t.step)
			t.last = pts
			return send(m, t.enc, t.stream, t.pkt, t.frame, t.step)
		}
		t.yuv.SetGeometry(t.w, t.h, t.formats[NV12])
		t.yuv.SetPlane(0, unsafe.Pointer(&f.Data[0]), stride)
		t.yuv.SetPlane(1, unsafe.Pointer(&uv[0]), uvStride)
		err := t.encode(m, t.yuv, pts)
		t.yuv.SetPlane(0, nil, 0)
		t.yuv.SetPlane(1, nil, 0)
		runtime.KeepAlive(f.Data)
		runtime.KeepAlive(uv)
		return err
	}
	return fmt.Errorf("mediafile: unknown pixel format %q; use bgra, bgrx, rgba or nv12", f.Format)
}

// fits reports n bytes holding rows rows of row bytes each, stride bytes apart, with the stride within FFmpeg's int32 line size. It divides rather than multiplies, so a huge stride cannot overflow past the check and let swscale read outside the buffer.
func fits(n, stride, rows, row int) bool {
	return row > 0 && stride >= row && stride <= math.MaxInt32 && n >= row && (n-row)/stride >= rows-1
}

// encode converts src into the encoder's pixel format and encodes it with the timestamp pts.
func (t *videoTrack) encode(m *ffmpeg.Muxer, src *ffmpeg.Frame, pts int64) error {
	if err := t.frame.MakeWritable(); err != nil {
		return err
	}
	if err := t.scaler.Convert(t.frame, src); err != nil {
		return err
	}
	t.frame.SetPTS(pts)
	t.frame.SetDuration(t.step)
	t.last = pts
	return send(m, t.enc, t.stream, t.pkt, t.frame, t.step)
}

// pixels are img's RGBA rows, straight alpha when the track keeps alpha
// and premultiplied, as over black, when it does not.
func (t *videoTrack) pixels(img image.Image) ([]byte, int, error) {
	b := img.Bounds()
	if b.Dx() != t.w || b.Dy() != t.h {
		return nil, 0, fmt.Errorf("mediafile: a frame of %dx%d in a %dx%d video", b.Dx(), b.Dy(), t.w, t.h)
	}
	switch m := img.(type) {
	case *image.RGBA:
		pix := m.Pix[m.PixOffset(b.Min.X, b.Min.Y):]
		if !t.alpha {
			return pix, m.Stride, nil
		}
		return t.convert(pix, m.Stride, unpremultiply), t.w * 4, nil
	case *image.NRGBA:
		pix := m.Pix[m.PixOffset(b.Min.X, b.Min.Y):]
		if t.alpha {
			return pix, m.Stride, nil
		}
		return t.convert(pix, m.Stride, premultiply), t.w * 4, nil
	}
	dst := &image.RGBA{Pix: t.buffer(), Stride: t.w * 4, Rect: image.Rect(0, 0, t.w, t.h)}
	draw.Draw(dst, dst.Rect, img, b.Min, draw.Src)
	if t.alpha {
		unpremultiply(dst.Pix, dst.Pix)
	}
	return dst.Pix, dst.Stride, nil
}

func (t *videoTrack) buffer() []byte {
	if n := t.w * t.h * 4; len(t.buf) != n {
		t.buf = make([]byte, n)
	}
	return t.buf
}

// convert runs fn over each row of pix into the track's buffer.
func (t *videoTrack) convert(pix []byte, stride int, fn func(dst, src []byte)) []byte {
	buf, row := t.buffer(), t.w*4
	if stride == row {
		fn(buf, pix[:t.h*row])
		return buf
	}
	for y := range t.h {
		fn(buf[y*row:(y+1)*row], pix[y*stride:y*stride+row])
	}
	return buf
}

func copyPlane(dst *ffmpeg.Frame, plane int, src []byte, srcStride, rowBytes, rows int) {
	if rows == 0 || rowBytes == 0 {
		return
	}
	dp, dstStride := dst.Plane(plane)
	dstBytes := unsafe.Slice((*byte)(dp), dstStride*rows)
	if dstStride == rowBytes && srcStride == rowBytes {
		copy(dstBytes[:rows*rowBytes], src[:rows*rowBytes])
		return
	}
	for y := range rows {
		copy(dstBytes[y*dstStride:y*dstStride+rowBytes], src[y*srcStride:y*srcStride+rowBytes])
	}
}

// unpremulTable precomputes exact 16-bit fixed-point reciprocals so
// (c*inv + bias) >> 16 == (c*255 + a/2) / a for every c in [0, 255] and a in [1, 254].
var unpremulTable [256]struct {
	inv, bias uint32
}

func init() {
	for a := uint32(1); a < 255; a++ {
		unpremulTable[a].inv = ((255 << 16) + a - 1) / a
		unpremulTable[a].bias = (((a >> 1) << 16) + a - 1) / a
	}
	unpremulTable[255].inv = 1 << 16
}

type alphaJob struct {
	dst     []byte
	src     []byte
	n       int
	unpre   bool
	nextOff atomic.Int64
	wg      sync.WaitGroup
	run     func()
}

var alphaJobPool = sync.Pool{New: func() any {
	j := new(alphaJob)
	j.run = j.work
	return j
}}

const alphaChunkBytes = 256 << 10

func (j *alphaJob) workLoop() {
	for {
		off := int(j.nextOff.Add(alphaChunkBytes) - alphaChunkBytes)
		if off >= j.n {
			return
		}
		end := min(off+alphaChunkBytes, j.n)
		if j.unpre {
			unpremultiplySlice(j.dst[off:end], j.src[off:end])
		} else {
			premultiplySlice(j.dst[off:end], j.src[off:end])
		}
	}
}

func (j *alphaJob) work() {
	j.workLoop()
	j.wg.Done()
}

func runAlpha(dst, src []byte, unpre bool) {
	n := len(src) &^ 3
	if n == 0 {
		return
	}
	if n < 2*alphaChunkBytes {
		if unpre {
			unpremultiplySlice(dst[:n], src[:n])
		} else {
			premultiplySlice(dst[:n], src[:n])
		}
		return
	}
	workers := min(runtime.GOMAXPROCS(0), 8, n/alphaChunkBytes)
	if workers <= 1 {
		if unpre {
			unpremultiplySlice(dst[:n], src[:n])
		} else {
			premultiplySlice(dst[:n], src[:n])
		}
		return
	}
	j := alphaJobPool.Get().(*alphaJob)
	j.dst, j.src, j.n, j.unpre = dst[:n], src[:n], n, unpre
	j.nextOff.Store(0)
	j.wg.Add(workers - 1)
	for range workers - 1 {
		go j.run()
	}
	j.workLoop()
	j.wg.Wait()
	j.dst, j.src = nil, nil
	alphaJobPool.Put(j)
}

func premultiply(dst, src []byte)   { runAlpha(dst, src, false) }
func unpremultiply(dst, src []byte) { runAlpha(dst, src, true) }

func premultiplySlice(d, s []byte) {
	le := binary.LittleEndian
	for len(s) >= 8 && len(d) >= 8 {
		p := le.Uint64(s[:8])
		px0 := uint32(p)
		a0 := px0 >> 24
		r0 := (px0&0xff)*a0 + 128
		g0 := ((px0>>8)&0xff)*a0 + 128
		b0 := ((px0>>16)&0xff)*a0 + 128
		r0 = (r0 + (r0 >> 8)) >> 8
		g0 = (g0 + (g0 >> 8)) >> 8
		b0 = (b0 + (b0 >> 8)) >> 8
		o0 := uint64(r0 | g0<<8 | b0<<16 | a0<<24)

		px1 := uint32(p >> 32)
		a1 := px1 >> 24
		r1 := (px1&0xff)*a1 + 128
		g1 := ((px1>>8)&0xff)*a1 + 128
		b1 := ((px1>>16)&0xff)*a1 + 128
		r1 = (r1 + (r1 >> 8)) >> 8
		g1 = (g1 + (g1 >> 8)) >> 8
		b1 = (b1 + (b1 >> 8)) >> 8
		o1 := uint64(r1 | g1<<8 | b1<<16 | a1<<24)

		le.PutUint64(d[:8], o0|o1<<32)
		s = s[8:]
		d = d[8:]
	}
	if len(s) >= 4 && len(d) >= 4 {
		px := le.Uint32(s[:4])
		a := px >> 24
		r := (px&0xff)*a + 128
		g := ((px>>8)&0xff)*a + 128
		b := ((px>>16)&0xff)*a + 128
		r = (r + (r >> 8)) >> 8
		g = (g + (g >> 8)) >> 8
		b = (b + (b >> 8)) >> 8
		le.PutUint32(d[:4], r|g<<8|b<<16|a<<24)
	}
}

func unpremultiplySlice(d, s []byte) {
	lut := &unpremulTable
	le := binary.LittleEndian
	for len(s) >= 8 && len(d) >= 8 {
		p := le.Uint64(s[:8])
		px0 := uint32(p)
		a0 := px0 >> 24
		e0 := lut[a0]
		r0 := min(255, ((px0&0xff)*e0.inv+e0.bias)>>16)
		g0 := min(255, (((px0>>8)&0xff)*e0.inv+e0.bias)>>16)
		b0 := min(255, (((px0>>16)&0xff)*e0.inv+e0.bias)>>16)
		o0 := uint64(r0 | g0<<8 | b0<<16 | a0<<24)

		px1 := uint32(p >> 32)
		a1 := px1 >> 24
		e1 := lut[a1]
		r1 := min(255, ((px1&0xff)*e1.inv+e1.bias)>>16)
		g1 := min(255, (((px1>>8)&0xff)*e1.inv+e1.bias)>>16)
		b1 := min(255, (((px1>>16)&0xff)*e1.inv+e1.bias)>>16)
		o1 := uint64(r1 | g1<<8 | b1<<16 | a1<<24)

		le.PutUint64(d[:8], o0|o1<<32)
		s = s[8:]
		d = d[8:]
	}
	if len(s) >= 4 && len(d) >= 4 {
		px := le.Uint32(s[:4])
		a := px >> 24
		e := lut[a]
		r := min(255, ((px&0xff)*e.inv+e.bias)>>16)
		g := min(255, (((px>>8)&0xff)*e.inv+e.bias)>>16)
		b := min(255, (((px>>16)&0xff)*e.inv+e.bias)>>16)
		le.PutUint32(d[:4], r|g<<8|b<<16|a<<24)
	}
}

func (t *videoTrack) flush(m *ffmpeg.Muxer) error {
	return send(m, t.enc, t.stream, t.pkt, nil, t.step)
}

func (t *videoTrack) close() {
	t.scaler.Close()
	for _, f := range []**ffmpeg.Frame{&t.frame, &t.src, &t.yuv} {
		if *f != nil {
			(*f).Free()
			*f = nil
		}
	}
	if t.pkt != nil {
		t.pkt.Free()
		t.pkt = nil
	}
	if t.enc != nil {
		t.enc.Close()
		t.enc = nil
	}
}

// audioTrack resamples interleaved float32 samples where the codec needs
// another rate, cuts them into the encoder's frames and encodes them.
type audioTrack struct {
	enc            *ffmpeg.Encoder
	stream         int
	channels, rate int
	format         int32
	planar, s16    bool
	frameSize      int
	conv           *ffmpeg.RateConverter
	pending        []float32 // samples at the encoder's rate not yet in a frame
	frame          *ffmpeg.Frame
	pkt            *ffmpeg.Packet
	pts            int64
}

func newAudioTrack(m *ffmpeg.Muxer, container string, a AudioStream) (*audioTrack, error) {
	name, perChannel := audioCodec(container)
	if !ffmpeg.HasEncoder(name) {
		return nil, fmt.Errorf("%w: the FFmpeg libraries have no %s encoder", ErrNoEncoder, name)
	}
	t := &audioTrack{channels: a.Channels, rate: a.SampleRate, format: -1}
	if rates := ffmpeg.EncoderSampleRates(name); rates != nil && !slices.Contains(rates, t.rate) {
		t.rate = 48000
	}
	formats := ffmpeg.EncoderSampleFormats(name)
	for _, want := range []string{"flt", "fltp", "s16"} {
		if f := ffmpeg.SampleFormat(want); formats == nil || slices.Contains(formats, f) {
			t.format = f
			break
		}
	}
	if t.format < 0 {
		return nil, fmt.Errorf("mediafile: %s takes no float or 16-bit samples", name)
	}
	t.planar = ffmpeg.SampleFormatPlanar(t.format)
	t.s16 = ffmpeg.SampleFormatName(t.format) == "s16"
	bitrate := a.Bitrate
	if bitrate <= 0 {
		bitrate = perChannel * a.Channels
	}
	var err error
	t.enc, err = ffmpeg.NewAudioEncoder(ffmpeg.AudioEncoderConfig{
		Name: name, SampleRate: t.rate, Channels: a.Channels, SampleFormat: t.format,
		BitRate: int64(bitrate), GlobalHeader: m.GlobalHeader(),
	})
	if err != nil {
		return nil, err
	}
	if t.stream, err = m.AddStream(t.enc, ""); err != nil {
		t.close()
		return nil, err
	}
	if t.rate != a.SampleRate {
		if t.conv, err = ffmpeg.NewRateConverter(a.SampleRate, t.rate, a.Channels); err != nil {
			t.close()
			return nil, err
		}
	}
	if t.frameSize = t.enc.FrameSize(); t.frameSize <= 0 {
		t.frameSize = 1024
	}
	t.frame, t.pkt = ffmpeg.NewFrame(), ffmpeg.NewPacket()
	if t.frame == nil || t.pkt == nil {
		t.close()
		return nil, errors.New("mediafile: out of memory")
	}
	return t, nil
}

// write encodes samples' whole frames and keeps the rest for the next
// call; final encodes the rest too, in a shorter last frame, and drains
// the encoder.
func (t *audioTrack) write(m *ffmpeg.Muxer, samples []float32, final bool) error {
	if t.conv != nil {
		var err error
		if samples, err = t.conv.Convert(samples); err != nil {
			return err
		}
	}
	frame := t.frameSize * t.channels
	if len(t.pending) > 0 {
		need := min(frame-len(t.pending), len(samples))
		t.pending = append(t.pending, samples[:need]...)
		samples = samples[need:]
		if len(t.pending) >= frame || (final && len(t.pending) > 0 && len(samples) == 0) {
			if err := t.encode(m, t.pending); err != nil {
				return err
			}
			t.pending = t.pending[:0]
		}
	}
	for len(samples) >= frame {
		if err := t.encode(m, samples[:frame]); err != nil {
			return err
		}
		samples = samples[frame:]
	}
	if len(samples) > 0 {
		if final {
			if err := t.encode(m, samples); err != nil {
				return err
			}
		} else {
			t.pending = append(t.pending, samples...)
		}
	}
	if final {
		return send(m, t.enc, t.stream, t.pkt, nil, 0)
	}
	return nil
}

// encode encodes one frame of samples.
func (t *audioTrack) encode(m *ffmpeg.Muxer, samples []float32) error {
	n := len(samples) / t.channels
	// A new buffer each frame, as the encoder may keep the last.
	if err := t.frame.AllocAudio(n, t.format, t.rate, t.channels); err != nil {
		return err
	}
	switch {
	case t.planar:
		switch t.channels {
		case 1:
			p, _ := t.frame.Plane(0)
			copy(unsafe.Slice((*float32)(p), n), samples)
		case 2:
			p0, _ := t.frame.Plane(0)
			p1, _ := t.frame.Plane(1)
			l := unsafe.Slice((*float32)(p0), n)
			r := unsafe.Slice((*float32)(p1), n)
			if n > 0 {
				_ = samples[2*n-1]
				_ = l[n-1]
				_ = r[n-1]
				i := 0
				for ; i+3 < n; i += 4 {
					l[i], r[i] = samples[2*i], samples[2*i+1]
					l[i+1], r[i+1] = samples[2*i+2], samples[2*i+3]
					l[i+2], r[i+2] = samples[2*i+4], samples[2*i+5]
					l[i+3], r[i+3] = samples[2*i+6], samples[2*i+7]
				}
				for ; i < n; i++ {
					l[i] = samples[2*i]
					r[i] = samples[2*i+1]
				}
			}
		default:
			for c := range t.channels {
				p, _ := t.frame.Plane(c)
				plane := unsafe.Slice((*float32)(p), n)
				for i := range n {
					plane[i] = samples[i*t.channels+c]
				}
			}
		}
	case t.s16:
		p, _ := t.frame.Plane(0)
		out := unsafe.Slice((*int16)(p), len(samples))
		if len(samples) > 0 {
			_ = out[len(samples)-1]
			for i, s := range samples {
				out[i] = sampleToInt16(s)
			}
		}
	default:
		p, _ := t.frame.Plane(0)
		copy(unsafe.Slice((*float32)(p), len(samples)), samples)
	}
	t.frame.SetPTS(t.pts)
	t.pts += int64(n)
	err := send(m, t.enc, t.stream, t.pkt, t.frame, 0)
	t.frame.Unref()
	return err
}

func sampleToInt16(s float32) int16 {
	if s > -1 && s < 1 {
		v := float64(s) * 32767
		return int16(v + math.Copysign(0.5, v))
	}
	if s >= 1 {
		return 32767
	}
	if s <= -1 {
		return -32767
	}
	return 0
}

func (t *audioTrack) close() {
	if t.conv != nil {
		t.conv.Close()
		t.conv = nil
	}
	if t.frame != nil {
		t.frame.Free()
		t.frame = nil
	}
	if t.pkt != nil {
		t.pkt.Free()
		t.pkt = nil
	}
	if t.enc != nil {
		t.enc.Close()
		t.enc = nil
	}
}
