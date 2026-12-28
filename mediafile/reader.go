package mediafile

import (
	"errors"
	"fmt"
	"image"
	"io"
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

// ErrReaderClosed is what a VideoReader's Frame and Next return after Close.
var ErrReaderClosed = errors.New("mediafile: the video reader is closed")

// ReadConfig is how OpenVideo decodes.
type ReadConfig struct {
	// Hardware decodes H.264, HEVC, VP9 without alpha and AV1 on the
	// platform's hardware decoder (VideoToolbox, D3D11VA or VAAPI) when
	// it opens. Those standards define decoding to the bit, so its
	// pictures are software decoding's; other codecs, and a device that
	// fails, decode in software. False decodes everything in software.
	Hardware bool
	// MaxWidth, when above 0, scales pictures wider than it upright down to that width as they convert, keeping their aspect ratio; narrower ones keep their size. 0 keeps every picture's size.
	MaxWidth int
}

// VideoInfo describes the video track a VideoReader reads.
type VideoInfo struct {
	// Codec is the codec's FFmpeg name, such as "h264" or "prores".
	Codec string
	// Width and Height are the size of Frame's pictures, turned upright and scaled to ReadConfig's MaxWidth.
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
	maxWidth int
	dec      *ffmpeg.Decoder
	alpha    *ffmpeg.Decoder // VP9's alpha pictures, from WebM's BlockAdditional
	alphas   []*ffmpeg.Frame // alpha pictures decoded before their colour ones
	pkt      *ffmpeg.Packet
	apkt     *ffmpeg.Packet
	// cur is the picture showing at the last time asked, next the one
	// after it, nil after the last. first reports cur the stream's first.
	cur, next *picture
	first     bool
	// given reports cur returned by Frame or Next, so Next goes on to the one after it.
	given    bool
	draining bool
	lastPTS  int64
	// intra reports every picture decoded so far a keyframe, so seeking
	// costs no more than decoding the next.
	intra   bool
	scaler  ffmpeg.Scaler
	wrap    *ffmpeg.Frame // a colour picture with its alpha plane
	buf     unsafe.Pointer
	bufSize int
	pix     []byte // cur's pixels, upright
	pixW    int    // pix's size, upright
	pixH    int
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
	if cfg.MaxWidth < 0 {
		return nil, fmt.Errorf("mediafile: maximum width %d must not be negative", cfg.MaxWidth)
	}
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
	r := &VideoReader{in: in, intra: true, maxWidth: cfg.MaxWidth}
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
	r.info.Width, r.info.Height = r.size(r.info.Width, r.info.Height)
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
		if r.alpha, err = ffmpeg.NewRawDecoder("vp9", 1, "", 0); err != nil {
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

// retry runs do, and when the hardware decoder fails it runs it again on a software one. A failure drops the reader's pictures, so the next call seeks rather than going on from a picture whose successor never decoded, which Next would take for the last.
func (r *VideoReader) retry(do func() error) error {
	err := do()
	if err != nil && r.dec.HWDevice != "" {
		r.drop()
		r.hardware = false
		if err = r.openDecoder(); err == nil {
			err = do()
		}
	}
	if err != nil {
		r.drop()
	}
	return err
}

// drop frees the reader's pictures.
func (r *VideoReader) drop() {
	r.cur.free()
	r.next.free()
	r.cur, r.next, r.first, r.given, r.pixOf = nil, nil, false, false, nil
}

// size is the upright size a w×h picture converts to: turned as the stream asks and no wider than maxWidth.
func (r *VideoReader) size(w, h int) (int, int) {
	if r.info.Rotation == 90 || r.info.Rotation == 270 {
		w, h = h, w
	}
	if r.maxWidth > 0 && w > r.maxWidth {
		h = max(int(math.Round(float64(h)*float64(r.maxWidth)/float64(w))), 1)
		w = r.maxWidth
	}
	return w, h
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
	return r.image()
}

// Next returns the picture after the one Frame or Next last returned, or the first when neither has, and the time it starts at, so calling it alone visits every picture once in presentation order. After the last it returns io.EOF, and after a call that failed to decode it returns an error until Frame reads again. The picture is as Frame gives it.
func (r *VideoReader) Next() (image.Image, time.Duration, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, 0, ErrReaderClosed
	}
	if r.cur == nil {
		// A failed Frame or Next left no picture to go on from.
		return nil, 0, errors.New("mediafile: the reader has no picture to go on from; call Frame")
	}
	if r.given {
		if r.next == nil {
			return nil, 0, io.EOF
		}
		pts, retried := r.next.pts, false
		err := r.retry(func() error {
			if retried {
				// The software decoder starts again from the keyframe.
				return r.seekTo(pts)
			}
			retried = true
			return r.advance()
		})
		if err != nil {
			return nil, 0, err
		}
	}
	return r.image()
}

// image returns cur as a new upright picture and the time it starts at.
func (r *VideoReader) image() (image.Image, time.Duration, error) {
	pix, err := r.pixels()
	if err != nil {
		return nil, 0, err
	}
	r.given = true
	w, h := r.pixW, r.pixH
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
	r.cur, r.next, r.first, r.given = r.next, nil, false, false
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
	r.drop()
	r.draining = false
	r.lastPTS = ffmpeg.NoPTS
}

// decode returns the next picture in presentation order, nil after the
// last.
func (r *VideoReader) decode() (*picture, error) {
	f := ffmpeg.NewFrame()
	if f == nil {
		return nil, errors.New("mediafile: out of memory")
	}
	for {
		err := r.dec.Receive(f)
		if err == nil {
			return r.picture(f)
		}
		if ffmpeg.IsEOF(err) || ffmpeg.IsAgain(err) && r.draining {
			f.Free()
			return nil, nil
		}
		if !ffmpeg.IsAgain(err) {
			f.Free()
			return nil, err
		}
		if err := r.feed(); err != nil {
			f.Free()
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
		if pys == w && ys == w {
			copy(py[:h*w], y[:h*w])
		} else {
			for row := range h {
				copy(py[row*pys:row*pys+w], y[row*ys:])
			}
		}
		for row := range ch {
			src := uv[row*uvs : row*uvs+2*cw]
			u := pu[row*pus : row*pus+cw]
			v := pv[row*pvs : row*pvs+cw]
			x := 0
			for ; x+3 < cw; x += 4 {
				s := src[2*x : 2*x+8]
				u[x], v[x] = s[0], s[1]
				u[x+1], v[x+1] = s[2], s[3]
				u[x+2], v[x+2] = s[4], s[5]
				u[x+3], v[x+3] = s[6], s[7]
			}
			for ; x < cw; x++ {
				u[x], v[x] = src[2*x], src[2*x+1]
			}
		}
	} else {
		u16 := func(b []byte) []uint16 { return unsafe.Slice((*uint16)(unsafe.Pointer(unsafe.SliceData(b))), len(b)/2) }
		for row := range h {
			src, dst := u16(y[row*ys:row*ys+2*w]), u16(py[row*pys:row*pys+2*w])
			x := 0
			for ; x+3 < w; x += 4 {
				dst[x] = src[x] >> shift
				dst[x+1] = src[x+1] >> shift
				dst[x+2] = src[x+2] >> shift
				dst[x+3] = src[x+3] >> shift
			}
			for ; x < w; x++ {
				dst[x] = src[x] >> shift
			}
		}
		for row := range ch {
			src := u16(uv[row*uvs : row*uvs+4*cw])
			u := u16(pu[row*pus : row*pus+2*cw])
			v := u16(pv[row*pvs : row*pvs+2*cw])
			x := 0
			for ; x+3 < cw; x += 4 {
				u[x], v[x] = src[2*x]>>shift, src[2*x+1]>>shift
				u[x+1], v[x+1] = src[2*x+2]>>shift, src[2*x+3]>>shift
				u[x+2], v[x+2] = src[2*x+4]>>shift, src[2*x+5]>>shift
				u[x+3], v[x+3] = src[2*x+6]>>shift, src[2*x+7]>>shift
			}
			for ; x < cw; x++ {
				u[x], v[x] = src[2*x]>>shift, src[2*x+1]>>shift
			}
		}
	}
	f.Free()
	return p, nil
}

// pixels converts cur to RGBA, upright and no wider than maxWidth, once.
func (r *VideoReader) pixels() ([]byte, error) {
	if r.pixOf == r.cur {
		if r.info.Rotation == 0 {
			return unsafe.Slice((*byte)(r.buf), r.pixW*r.pixH*4), nil
		}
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
	uw, uh := r.size(w, h)
	sw, sh := uw, uh // the converted size before turning
	if r.info.Rotation == 90 || r.info.Rotation == 270 {
		sw, sh = uh, uw
	}
	n := sw * sh * 4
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
	err := r.scaler.Scale(src, r.buf, sw*4, sw, sh)
	for i := range 4 {
		r.wrap.SetPlane(i, nil, 0)
	}
	if err != nil {
		return nil, err
	}
	raw := unsafe.Slice((*byte)(r.buf), n)
	if r.info.Rotation == 0 {
		r.pixW, r.pixH, r.pixOf = uw, uh, r.cur
		return raw, nil
	}
	if cap(r.pix) < n {
		r.pix = make([]byte, n)
	}
	r.pix = r.pix[:n]
	rotate(r.pix, raw, sw, sh, r.info.Rotation)
	r.pixW, r.pixH, r.pixOf = uw, uh, r.cur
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
	if w <= 0 || h <= 0 {
		return
	}
	n := w * h
	d := unsafe.Slice((*uint32)(unsafe.Pointer(unsafe.SliceData(dst))), n)
	s := unsafe.Slice((*uint32)(unsafe.Pointer(unsafe.SliceData(src))), n)
	const tileX = 32
	switch deg {
	case 90: // dst is h×w; src (x, y) goes to (h-1-y, x)
		h8 := h &^ 7
		for x0 := 0; x0 < w; x0 += tileX {
			xEnd := min(x0+tileX, w)
			tw := xEnd - x0
			for y := h - 1; y >= h8; y-- {
				row := s[y*w+x0 : y*w+xEnd]
				dy := h - 1 - y
				for dx, v := range row {
					d[(x0+dx)*h+dy] = v
				}
			}
			for y := h8 - 8; y >= 0; y -= 8 {
				s0 := s[y*w+x0 : y*w+xEnd]
				s1 := s[(y+1)*w+x0 : (y+1)*w+xEnd]
				s2 := s[(y+2)*w+x0 : (y+2)*w+xEnd]
				s3 := s[(y+3)*w+x0 : (y+3)*w+xEnd]
				s4 := s[(y+4)*w+x0 : (y+4)*w+xEnd]
				s5 := s[(y+5)*w+x0 : (y+5)*w+xEnd]
				s6 := s[(y+6)*w+x0 : (y+6)*w+xEnd]
				s7 := s[(y+7)*w+x0 : (y+7)*w+xEnd]
				_ = s7[tw-1]
				base := h - y - 8
				for dx := range tw {
					drow := d[(x0+dx)*h+base : (x0+dx)*h+base+8]
					drow[7] = s0[dx]
					drow[6] = s1[dx]
					drow[5] = s2[dx]
					drow[4] = s3[dx]
					drow[3] = s4[dx]
					drow[2] = s5[dx]
					drow[1] = s6[dx]
					drow[0] = s7[dx]
				}
			}
		}
	case 180:
		_ = d[n-1]
		_ = s[n-1]
		i := 0
		for ; i+7 < n; i += 8 {
			j := n - 1 - i
			d[j] = s[i]
			d[j-1] = s[i+1]
			d[j-2] = s[i+2]
			d[j-3] = s[i+3]
			d[j-4] = s[i+4]
			d[j-5] = s[i+5]
			d[j-6] = s[i+6]
			d[j-7] = s[i+7]
		}
		for ; i < n; i++ {
			d[n-1-i] = s[i]
		}
	case 270: // dst is h×w; src (x, y) goes to (y, w-1-x)
		h8 := h &^ 7
		for x0 := 0; x0 < w; x0 += tileX {
			xEnd := min(x0+tileX, w)
			tw := xEnd - x0
			for y := 0; y < h8; y += 8 {
				s0 := s[y*w+x0 : y*w+xEnd]
				s1 := s[(y+1)*w+x0 : (y+1)*w+xEnd]
				s2 := s[(y+2)*w+x0 : (y+2)*w+xEnd]
				s3 := s[(y+3)*w+x0 : (y+3)*w+xEnd]
				s4 := s[(y+4)*w+x0 : (y+4)*w+xEnd]
				s5 := s[(y+5)*w+x0 : (y+5)*w+xEnd]
				s6 := s[(y+6)*w+x0 : (y+6)*w+xEnd]
				s7 := s[(y+7)*w+x0 : (y+7)*w+xEnd]
				_ = s7[tw-1]
				for dx := range tw {
					drow := d[(w-1-(x0+dx))*h+y : (w-1-(x0+dx))*h+y+8]
					drow[0] = s0[dx]
					drow[1] = s1[dx]
					drow[2] = s2[dx]
					drow[3] = s3[dx]
					drow[4] = s4[dx]
					drow[5] = s5[dx]
					drow[6] = s6[dx]
					drow[7] = s7[dx]
				}
			}
			for y := h8; y < h; y++ {
				row := s[y*w+x0 : y*w+xEnd]
				for dx, v := range row {
					d[(w-1-(x0+dx))*h+y] = v
				}
			}
		}
	}
}

// Close frees the reader. Frame and Next then return ErrReaderClosed.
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
