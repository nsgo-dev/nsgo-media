package mediafile

import (
	"errors"
	"fmt"
	"image"
	"math"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// ErrReaderClosed is what a VideoReader's Frame returns after Close.
var ErrReaderClosed = errors.New("mediafile: the video reader is closed")

// ReadConfig is how OpenVideo decodes.
type ReadConfig struct {
	// Hardware decodes H.264, HEVC, VP9 without alpha and AV1 on the
	// platform's hardware decoder (VideoToolbox, D3D11VA or VAAPI) when
	// it opens. Those standards define decoding to the bit, so its
	// pictures are software decoding's; other codecs, and a device that
	// fails, decode in software. False decodes everything in software.
	Hardware bool
}

// VideoInfo describes the video track a VideoReader reads.
type VideoInfo struct {
	// Codec is the codec's FFmpeg name, such as "h264" or "prores".
	Codec string
	// Width and Height are the size of Frame's pictures, turned upright.
	Width, Height int
	// Rotation is the clockwise turn in degrees, 0, 90, 180 or 270, the
	// file asks the picture to be shown at, which Frame has applied.
	Rotation int
	// RateNum/RateDen is the average frame rate; both are 0 when the
	// file gives none.
	RateNum, RateDen int
	// Duration is the track's duration, 0 when the file gives none.
	Duration time.Duration
	// Alpha reports pictures with alpha: ProRes 4444 with an alpha
	// channel, VP9 with WebM's alpha, or another format that carries it.
	Alpha bool
}

// VideoReader reads the pictures of a video file's first video track, as
// they show at a time. It needs no window and decodes on the goroutine
// that calls it. Its methods are safe to call from any goroutine, and
// calls on one reader run one at a time; decode in parallel with a reader
// each, which may read the same file.
type VideoReader struct {
	mu       sync.Mutex
	in       *ffmpeg.Input
	stream   *ffmpeg.Stream
	tb       ffmpeg.Rational
	start    int64 // the stream's first timestamp, time 0
	info     VideoInfo
	hardware bool // the codec may decode on hardware
	dec      *ffmpeg.Decoder
	alpha    *ffmpeg.Decoder // VP9's alpha pictures, from WebM's BlockAdditional
	alphas   []*ffmpeg.Frame // alpha pictures decoded before their colour ones
	pkt      *ffmpeg.Packet
	apkt     *ffmpeg.Packet
	// cur is the picture showing at the last time asked, next the one
	// after it, nil after the last. first reports cur the stream's first.
	cur, next *picture
	first     bool
	draining  bool
	lastPTS   int64
	// intra reports every picture decoded so far a keyframe, so seeking
	// costs no more than decoding the next.
	intra   bool
	scaler  ffmpeg.Scaler
	wrap    *ffmpeg.Frame // a colour picture with its alpha plane
	buf     unsafe.Pointer
	bufSize int
	pix     []byte // cur's pixels, upright
	pixOf   *picture
	closed  bool
}

// picture is a decoded picture in memory, with its alpha from a separate
// decoder, and its presentation timestamp.
type picture struct {
	f, a *ffmpeg.Frame
	pts  int64
}

func (p *picture) free() {
	if p == nil {
		return
	}
	p.f.Free()
	if p.a != nil {
		p.a.Free()
	}
}

// forward is how far past the next picture Frame decodes on instead of
// seeking, which goes back to a keyframe.
const forward = 2 * time.Second

// OpenVideo opens the video file at path, such as MP4, MOV, MKV or WebM,
// to read its first video track's pictures.
func OpenVideo(path string, cfg ReadConfig) (*VideoReader, error) {
	if err := ffmpeg.Load(); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	in, err := ffmpeg.Open("file:"+abs, nil, new(atomic.Bool))
	if err != nil {
		return nil, err
	}
	r := &VideoReader{in: in, intra: true}
	for _, s := range in.Format.Streams() {
		if r.stream == nil && s.Params().Type() == ffmpeg.MediaVideo && !s.AttachedPicture() {
			r.stream = s
			s.SetDiscard(ffmpeg.DiscardDefault)
		} else {
			s.SetDiscard(ffmpeg.DiscardAll)
		}
	}
	if r.stream == nil {
		in.Close()
		return nil, errors.New("mediafile: the file has no video track")
	}
	par := r.stream.Params()
	r.tb = r.stream.TimeBase()
	if r.start = r.stream.StartTime(); r.start == ffmpeg.NoPTS {
		r.start = 0
	}
	rate := r.stream.AvgFrameRate()
	if rate.Num <= 0 || rate.Den <= 0 {
		rate = r.stream.RealFrameRate()
	}
	if rate.Num <= 0 || rate.Den <= 0 {
		rate = ffmpeg.Rational{}
	}
	duration := r.stream.Duration()
	if duration <= 0 {
		duration = max(in.Format.Duration(), 0)
	}
	codec := par.CodecName()
	vp9Alpha := codec == "vp9" && r.stream.Metadata()["alpha_mode"] == "1"
	r.info = VideoInfo{
		Codec:    codec,
		Width:    par.Width(),
		Height:   par.Height(),
		Rotation: par.Rotation(),
		RateNum:  int(rate.Num),
		RateDen:  int(rate.Den),
		Duration: duration,
		Alpha:    vp9Alpha || alphaPixelFormat(ffmpeg.PixelFormatName(par.Format())),
	}
	if r.info.Rotation == 90 || r.info.Rotation == 270 {
		r.info.Width, r.info.Height = r.info.Height, r.info.Width
	}
	switch codec {
	case "h264", "hevc", "av1":
		r.hardware = cfg.Hardware
	case "vp9":
		r.hardware = cfg.Hardware && !vp9Alpha
	}
	r.pkt, r.apkt, r.wrap = ffmpeg.NewPacket(), ffmpeg.NewPacket(), ffmpeg.NewFrame()
	if r.pkt == nil || r.apkt == nil || r.wrap == nil {
		r.release()
		return nil, errors.New("mediafile: out of memory")
	}
	if vp9Alpha {
		// The alpha is a second VP9 stream of its own, whose luma is the
		// alpha plane, decoded one packet at a time beside the picture.
		if r.alpha, err = ffmpeg.NewRawDecoder("vp9", 1, ""); err != nil {
			r.release()
			return nil, err
		}
	}
	if err := r.openDecoder(); err != nil {
		r.release()
		return nil, err
	}
	// The first picture, read from the start, so a file that does not
	// decode fails here and hardware that fails gives way at once.
	if err := r.retry(func() error { return r.seekTo(math.MinInt64) }); err != nil {
		r.release()
		return nil, err
	}
	return r, nil
}

// alphaPixelFormat reports a pixel format with an alpha channel.
func alphaPixelFormat(name string) bool {
	for _, p := range []string{"yuva", "rgba", "bgra", "argb", "abgr", "gbrap", "ya"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func hardwareDevice() string {
	switch runtime.GOOS {
	case "darwin", "ios":
		return "videotoolbox"
	case "windows":
		return "d3d11va"
	case "linux":
		return "vaapi"
	}
	return ""
}

// openDecoder opens the picture's decoder, on hardware when it may.
func (r *VideoReader) openDecoder() error {
	if r.dec != nil {
		r.dec.Close()
		r.dec = nil
	}
	if dev := hardwareDevice(); r.hardware && dev != "" {
		if d, err := ffmpeg.NewDecoder(r.stream.Params(), r.tb, 0, dev, 0); err == nil {
			r.dec = d
			return nil
		}
		r.hardware = false
	}
	d, err := ffmpeg.NewDecoder(r.stream.Params(), r.tb, 0, "", 0)
	if err != nil {
		return err
	}
	r.dec = d
	return nil
}

// retry runs do, and when the hardware decoder fails it runs it again on
// a software one.
func (r *VideoReader) retry(do func() error) error {
	err := do()
	if err == nil || r.dec.HWDevice == "" {
		return err
	}
	r.hardware = false
	if err := r.openDecoder(); err != nil {
		return err
	}
	return do()
}

// Info describes the video track.
func (r *VideoReader) Info() VideoInfo { return r.info }

// Hardware is the hardware device type the reader decodes on, such as
// "videotoolbox", or empty for software.
func (r *VideoReader) Hardware() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dec == nil {
		return ""
	}
	return r.dec.HWDevice
}

// Frame returns the picture showing at t, counted from the track's first
// picture, and the time that picture starts at: the last picture starting
// at or before t, not the keyframe before it. A time within half the
// file's timestamp unit of a picture's start counts as that picture's. A
// time before the first picture gives the first, one after the last the
// last.
//
// The picture is upright and new on every call, so the caller may keep
// or change it: an *image.NRGBA when Info reports alpha, else an
// *image.RGBA; HDR pictures are tone-mapped to sRGB. The same t gives the
// same pixels every time, however the reader got there. Reading forward
// decodes on from the last picture; going back or far ahead seeks to the
// keyframe before t and decodes from it.
func (r *VideoReader) Frame(t time.Duration) (image.Image, time.Duration, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, 0, ErrReaderClosed
	}
	target := r.start + int64(math.Round(t.Seconds()*float64(r.tb.Den)/float64(r.tb.Num)))
	if t < 0 {
		target = math.MinInt64
	}
	if err := r.retry(func() error { return r.show(target) }); err != nil {
		return nil, 0, err
	}
	pix, err := r.pixels()
	if err != nil {
		return nil, 0, err
	}
	w, h := r.cur.f.Width(), r.cur.f.Height()
	if r.info.Rotation == 90 || r.info.Rotation == 270 {
		w, h = h, w
	}
	at := r.tb.Duration(r.cur.pts - r.start)
	pix = slices.Clone(pix)
	if r.info.Alpha {
		return &image.NRGBA{Pix: pix, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}, at, nil
	}
	return &image.RGBA{Pix: pix, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}, at, nil
}

// show makes cur the picture showing at target.
func (r *VideoReader) show(target int64) error {
	if r.cur == nil || target < r.cur.pts && !r.first {
		return r.seekTo(target)
	}
	if r.next == nil || target < r.next.pts {
		return nil
	}
	limit := r.tb.Units(forward)
	if r.intra && r.info.RateNum > 0 {
		// A seek decodes two pictures, so two pictures ahead it costs less.
		limit = r.tb.Units(2 * time.Second * time.Duration(r.info.RateDen) / time.Duration(r.info.RateNum))
	}
	if target-r.next.pts > limit {
		return r.seekTo(target)
	}
	for r.next != nil && r.next.pts <= target {
		if err := r.advance(); err != nil {
			return err
		}
	}
	return nil
}

// advance makes next cur and decodes the one after it.
func (r *VideoReader) advance() error {
	r.cur.free()
	r.cur, r.next, r.first = r.next, nil, false
	next, err := r.decode()
	r.next = next
	return err
}

// seekTo seeks to the keyframe at or before target and decodes from it
// up to target. A keyframe whose first picture starts after target, as
// B-frames give where the index holds decoding times, sends it back
// further, up to the stream's start.
func (r *VideoReader) seekTo(target int64) error {
	var back int64
	step := max(r.tb.Units(time.Second), 1)
	for {
		ts := r.start
		atStart := target <= r.start || target-back <= r.start
		if !atStart {
			ts = target - back
		}
		r.reset()
		idx := r.stream.Index()
		if err := r.in.Format.Seek(idx, math.MinInt64, ts, ts, 0); err != nil {
			if !atStart {
				back = max(back*2, step)
				continue
			}
			if err := r.in.Format.Seek(idx, math.MinInt64, ts, math.MaxInt64, 0); err != nil {
				return err
			}
		}
		p, err := r.decode()
		if err != nil {
			return err
		}
		if p == nil {
			if atStart {
				return errors.New("mediafile: the video track has no picture")
			}
			back = max(back*2, step)
			continue
		}
		if p.pts > target && !atStart {
			p.free()
			back = max(back*2, step)
			continue
		}
		r.cur, r.first = p, atStart
		if r.next, err = r.decode(); err != nil {
			return err
		}
		for r.next != nil && r.next.pts <= target {
			if err := r.advance(); err != nil {
				return err
			}
		}
		return nil
	}
}

// reset drops the decoders' and the reader's pictures, as before a seek.
func (r *VideoReader) reset() {
	r.dec.Flush()
	if r.alpha != nil {
		r.alpha.Flush()
	}
	for _, a := range r.alphas {
		a.Free()
	}
	r.alphas = r.alphas[:0]
	r.cur.free()
	r.next.free()
	r.cur, r.next, r.first, r.pixOf = nil, nil, false, nil
	r.draining = false
	r.lastPTS = ffmpeg.NoPTS
}

// decode returns the next picture in presentation order, nil after the
// last.
func (r *VideoReader) decode() (*picture, error) {
	for {
		f := ffmpeg.NewFrame()
		if f == nil {
			return nil, errors.New("mediafile: out of memory")
		}
		err := r.dec.Receive(f)
		if err == nil {
			return r.picture(f)
		}
		f.Free()
		if ffmpeg.IsEOF(err) || ffmpeg.IsAgain(err) && r.draining {
			return nil, nil
		}
		if !ffmpeg.IsAgain(err) {
			return nil, err
		}
		if err := r.feed(); err != nil {
			return nil, err
		}
	}
}

// feed sends the decoders the track's next packet, or drains them at the
// file's end.
func (r *VideoReader) feed() error {
	for {
		err := r.in.Format.ReadPacket(r.pkt)
		if ffmpeg.IsEOF(err) {
			r.draining = true
			if r.alpha != nil {
				r.alpha.Send(nil)
				r.receiveAlpha()
			}
			if err := r.dec.Send(nil); err != nil && !ffmpeg.IsEOF(err) {
				return err
			}
			return nil
		}
		if err != nil {
			return err
		}
		if r.pkt.StreamIndex() != r.stream.Index() {
			r.pkt.Unref()
			continue
		}
		if r.alpha != nil {
			r.sendAlpha()
		}
		err = r.dec.Send(r.pkt)
		r.pkt.Unref()
		// A damaged packet is skipped, as a player skips it.
		if err != nil && !errors.Is(err, ffmpeg.ErrInvalidData) {
			return err
		}
		return nil
	}
}

// sendAlpha decodes the alpha WebM keeps beside the packet's picture, as
// BlockAdditional 1, timed as the packet.
func (r *VideoReader) sendAlpha() {
	data := r.pkt.BlockAdditional(1)
	if data == nil || r.apkt.SetData(data) != nil {
		return
	}
	r.apkt.SetTimestamps(r.pkt.PTS(), r.pkt.DTS())
	// An alpha that fails to decode leaves its picture opaque.
	r.alpha.Send(r.apkt)
	r.apkt.Unref()
	r.receiveAlpha()
}

func (r *VideoReader) receiveAlpha() {
	for {
		f := ffmpeg.NewFrame()
		if f == nil || r.alpha.Receive(f) != nil {
			f.Free()
			return
		}
		if len(r.alphas) == 32 {
			r.alphas[0].Free()
			r.alphas = slices.Delete(r.alphas, 0, 1)
		}
		r.alphas = append(r.alphas, f)
	}
}

// picture takes a decoded frame into memory, times it and joins its alpha.
func (r *VideoReader) picture(f *ffmpeg.Frame) (*picture, error) {
	pts, key, framePTS := f.BestEffortTimestamp(), f.Key(), f.PTS()
	if pts == ffmpeg.NoPTS {
		pts = 0
		if r.lastPTS != ffmpeg.NoPTS {
			pts = r.lastPTS + max(f.DurationTS(), 1)
		}
	}
	if f.Hardware() {
		sw, err := r.download(f)
		f.Free()
		if err != nil {
			return nil, err
		}
		f = sw
	}
	r.lastPTS = pts
	if !key {
		r.intra = false
	}
	p := &picture{f: f, pts: pts}
	for len(r.alphas) > 0 && r.alphas[0].PTS() < framePTS {
		r.alphas[0].Free()
		r.alphas = slices.Delete(r.alphas, 0, 1)
	}
	if len(r.alphas) > 0 && r.alphas[0].PTS() == framePTS {
		p.a = r.alphas[0]
		r.alphas = slices.Delete(r.alphas, 0, 1)
	}
	return p, nil
}

// download copies a hardware picture into memory as software decoding
// gives it, so the same conversion to RGBA follows: with the frame's
// properties, whose chroma location swscale follows for 10-bit pictures,
// and NV12 and P010 repacked into the planar format, which swscale
// converts on a path of its own that rounds otherwise on x86.
func (r *VideoReader) download(hw *ffmpeg.Frame) (*ffmpeg.Frame, error) {
	f := ffmpeg.NewFrame()
	if f == nil {
		return nil, errors.New("mediafile: out of memory")
	}
	if err := hw.TransferTo(f); err != nil {
		f.Free()
		return nil, fmt.Errorf("mediafile: copy a hardware picture: %w", err)
	}
	// The color description, chroma location and side data, which swscale
	// follows, as software decoding gives them.
	if err := f.CopyProps(hw); err != nil {
		f.Free()
		return nil, err
	}
	from, to := ffmpeg.PixelFormatName(f.Format()), ffmpeg.PixelFormatName(r.stream.Params().Format())
	var shift uint
	switch {
	case from == "nv12" && (to == "yuv420p" || to == "yuvj420p"):
	case from == "p010le" && to == "yuv420p10le":
		shift = 6
	default:
		return f, nil
	}
	w, h := f.Width(), f.Height()
	p := ffmpeg.NewFrame()
	if p == nil {
		f.Free()
		return nil, errors.New("mediafile: out of memory")
	}
	if err := p.AllocBuffer(w, h, r.stream.Params().Format()); err != nil {
		f.Free()
		p.Free()
		return nil, err
	}
	if err := p.CopyProps(f); err != nil {
		f.Free()
		p.Free()
		return nil, err
	}
	plane := func(fr *ffmpeg.Frame, i, rows int) ([]byte, int) {
		data, stride := fr.Plane(i)
		return unsafe.Slice((*byte)(data), stride*rows), stride
	}
	cw, ch := (w+1)/2, (h+1)/2
	y, ys := plane(f, 0, h)
	uv, uvs := plane(f, 1, ch)
	py, pys := plane(p, 0, h)
	pu, pus := plane(p, 1, ch)
	pv, pvs := plane(p, 2, ch)
	if shift == 0 {
		for row := range h {
			copy(py[row*pys:row*pys+w], y[row*ys:])
		}
		for row := range ch {
			src, u, v := uv[row*uvs:], pu[row*pus:], pv[row*pvs:]
			for x := range cw {
				u[x], v[x] = src[2*x], src[2*x+1]
			}
		}
	} else {
		u16 := func(b []byte) []uint16 { return unsafe.Slice((*uint16)(unsafe.Pointer(unsafe.SliceData(b))), len(b)/2) }
		for row := range h {
			src, dst := u16(y[row*ys:row*ys+2*w]), u16(py[row*pys:row*pys+2*w])
			for x, s := range src {
				dst[x] = s >> shift
			}
		}
		for row := range ch {
			src, u, v := u16(uv[row*uvs:row*uvs+4*cw]), u16(pu[row*pus:row*pus+2*cw]), u16(pv[row*pvs:row*pvs+2*cw])
			for x := range cw {
				u[x], v[x] = src[2*x]>>shift, src[2*x+1]>>shift
			}
		}
	}
	f.Free()
	return p, nil
}

// pixels converts cur to RGBA, upright, once.
func (r *VideoReader) pixels() ([]byte, error) {
	if r.pixOf == r.cur {
		return r.pix, nil
	}
	f := r.cur.f
	w, h := f.Width(), f.Height()
	src := f
	if a := r.cur.a; a != nil {
		if format := withAlpha(f, a); format >= 0 {
			r.wrap.SetGeometry(w, h, format)
			for i := range 3 {
				data, stride := f.Plane(i)
				r.wrap.SetPlane(i, data, stride)
			}
			data, stride := a.Plane(0)
			r.wrap.SetPlane(3, data, stride)
			r.wrap.CopyColor(f)
			src = r.wrap
		}
	}
	n := w * h * 4
	if n > r.bufSize {
		if r.buf != nil {
			ffmpeg.Free(r.buf)
		}
		if r.buf = ffmpeg.Alloc(n); r.buf == nil {
			r.bufSize = 0
			return nil, errors.New("mediafile: out of memory")
		}
		r.bufSize = n
	}
	err := r.scaler.Scale(src, r.buf, w*4, w, h)
	for i := range 4 {
		r.wrap.SetPlane(i, nil, 0)
	}
	if err != nil {
		return nil, err
	}
	raw := unsafe.Slice((*byte)(r.buf), n)
	if cap(r.pix) < n {
		r.pix = make([]byte, n)
	}
	r.pix = r.pix[:n]
	if r.info.Rotation == 0 {
		copy(r.pix, raw)
	} else {
		rotate(r.pix, raw, w, h, r.info.Rotation)
	}
	r.pixOf = r.cur
	return r.pix, nil
}

// withAlpha is the pixel format of f's planes with a's luma as their
// alpha, or -1 where they differ in depth or layout.
func withAlpha(f, a *ffmpeg.Frame) int32 {
	if f.Width() != a.Width() || f.Height() != a.Height() || f.Format() != a.Format() {
		return -1
	}
	switch ffmpeg.PixelFormatName(f.Format()) {
	case "yuv420p":
		return ffmpeg.PixelFormat("yuva420p")
	case "yuv420p10le":
		return ffmpeg.PixelFormat("yuva420p10le")
	case "yuv420p12le":
		return ffmpeg.PixelFormat("yuva420p12le")
	}
	return -1
}

// rotate turns src, w×h RGBA, clockwise by deg into dst.
func rotate(dst, src []byte, w, h, deg int) {
	d := unsafe.Slice((*uint32)(unsafe.Pointer(unsafe.SliceData(dst))), w*h)
	s := unsafe.Slice((*uint32)(unsafe.Pointer(unsafe.SliceData(src))), w*h)
	switch deg {
	case 90: // dst is h×w; src (x, y) goes to (h-1-y, x)
		for y := range h {
			for x, v := range s[y*w : (y+1)*w] {
				d[x*h+h-1-y] = v
			}
		}
	case 180:
		n := w * h
		for i, v := range s {
			d[n-1-i] = v
		}
	case 270: // src (x, y) goes to (y, w-1-x)
		for y := range h {
			for x, v := range s[y*w : (y+1)*w] {
				d[(w-1-x)*h+y] = v
			}
		}
	}
}

// Close frees the reader. Frame then returns ErrReaderClosed.
func (r *VideoReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	r.release()
	return nil
}

func (r *VideoReader) release() {
	if r.dec != nil {
		r.reset()
		r.dec.Close()
		r.dec = nil
	}
	if r.alpha != nil {
		r.alpha.Close()
		r.alpha = nil
	}
	r.scaler.Close()
	if r.buf != nil {
		ffmpeg.Free(r.buf)
		r.buf = nil
	}
	for _, p := range []**ffmpeg.Packet{&r.pkt, &r.apkt} {
		if *p != nil {
			(*p).Free()
			*p = nil
		}
	}
	if r.wrap != nil {
		r.wrap.Free()
		r.wrap = nil
	}
	r.in.Close()
}
