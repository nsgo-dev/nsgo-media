package codec

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"runtime"
	"unsafe"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
	"github.com/nsgo-dev/nsgo-media/internal/gpuframe"
)

// DecoderConfig configures a low-latency video decoder.
type DecoderConfig struct {
	// Codec is the stream codec name: H264, HEVC, AV1 or VP8; defaults to
	// H264 when empty.
	Codec string
	// SoftwareOnly skips hardware acceleration and decodes in software.
	SoftwareOnly bool
	// HardwareFrames is how many frames of DecodeHardware the caller may
	// hold at once; 0, the default, leaves DecodeHardware off. Each takes a
	// surface of GPU memory more. A view drawing pictures as they come
	// holds the one showing, the ones the GPU is still reading and the
	// next: 4 are commonly enough.
	HardwareFrames int
}

// Decoder decodes video access units into RGBA images ready for an NSGo
// view (core.ImageSource{Pixels: img}), into NV12 planes for a view that
// converts YUV on the GPU, or into frames that stay on the GPU. It prefers
// hardware decoding and falls back to software automatically on failure.
//
// Its methods must not run at the same time as each other. Only
// HardwareFrame.Release may run alongside them.
type Decoder struct {
	codec   string
	dec     *ffmpeg.Decoder
	pkt     *ffmpeg.Packet
	frame   *ffmpeg.Frame
	swFrame *ffmpeg.Frame
	swFrom  surfaceShape // what swFrame's buffers were made for
	scaler  ffmpeg.Scaler

	// held counts DecodeHardware's frames, nil when it is off.
	held *heldFrames
	// next are the hardware devices not tried yet, for a stream dec's
	// does not decode.
	next []string
	// pending is the error DecodeHardware returned for a picture it could
	// not hand out, nil for none: the picture is in frame and its unit in
	// pkt, for the next call with the same unit.
	pending error

	// nv12 holds a picture of another format converted for DecodeNV12,
	// through its own scaler so Decode and DecodeNV12 may be mixed.
	nv12       *ffmpeg.Frame
	nv12Scaler ffmpeg.Scaler
	nv12Fmt    int32

	closed bool
}

// NewDecoder opens a low-latency video decoder, preferring the platform's
// hardware decoder and falling back to software when unavailable. On Linux
// that is VAAPI, then NVIDIA's NVDEC, which also takes over a stream VAAPI
// turns out not to decode. VP8 always decodes in software. Decoders lists
// what this machine has.
func NewDecoder(cfg DecoderConfig) (*Decoder, error) {
	var devices []string
	if !cfg.SoftwareOnly {
		devices = hardwareDecodeDevices()
	}
	return openDecoder(cfg, devices)
}

// openDecoder opens a decoder on the first of devices that decodes, or in
// software.
func openDecoder(cfg DecoderConfig, devices []string) (*Decoder, error) {
	if cfg.Codec == "" {
		cfg.Codec = H264
	}
	if !supported(cfg.Codec) {
		return nil, fmt.Errorf("codec: unsupported codec %q", cfg.Codec)
	}
	if cfg.HardwareFrames < 0 {
		return nil, fmt.Errorf("codec: %d hardware frames", cfg.HardwareFrames)
	}
	if err := ffmpeg.Load(); err != nil {
		return nil, err
	}

	var dec *ffmpeg.Decoder
	for dec == nil && len(devices) > 0 {
		dec = openHardwareDecoder(cfg.Codec, devices[0], cfg.HardwareFrames)
		devices = devices[1:]
	}
	if dec == nil {
		var err error
		dec, err = newSoftwareDecoder(cfg.Codec)
		if err != nil {
			return nil, err
		}
	}

	pkt := ffmpeg.NewPacket()
	frame := ffmpeg.NewFrame()
	swFrame := ffmpeg.NewFrame()
	nv12 := ffmpeg.NewFrame()
	if pkt == nil || frame == nil || swFrame == nil || nv12 == nil {
		dec.Close()
		if pkt != nil {
			pkt.Free()
		}
		for _, f := range []*ffmpeg.Frame{frame, swFrame, nv12} {
			if f != nil {
				f.Free()
			}
		}
		return nil, errors.New("codec: out of memory")
	}

	d := &Decoder{
		codec:   cfg.Codec,
		dec:     dec,
		next:    devices,
		pkt:     pkt,
		frame:   frame,
		swFrame: swFrame,
		nv12:    nv12,
		nv12Fmt: ffmpeg.PixelFormat("nv12"),
	}
	if cfg.HardwareFrames > 0 {
		d.held = &heldFrames{limit: cfg.HardwareFrames}
	}
	return d, nil
}

// openHardwareDecoder opens codec's decoder on the device hw, for a caller
// who may hold frames of DecodeHardware's, or gives nil where hw does not
// decode codec.
func openHardwareDecoder(codec, hw string, frames int) *ffmpeg.Decoder {
	if needsSample(codec, hw) && !hardwareDecodes(codec, hw) {
		return nil
	}
	extra := frames
	if gpuframe.Copies || hw == "cuda" {
		extra = 0 // held frames keep no surface of the decoder's, and NVDEC's are never held
	}
	dec, err := ffmpeg.NewRawDecoder(codec, 1, hw, extra)
	if err != nil {
		return nil
	}
	return dec
}

func newSoftwareDecoder(codec string) (*ffmpeg.Decoder, error) {
	name := softwareDecoder(codec)
	if name == "" {
		return nil, fmt.Errorf("codec: no software %s decoder in these FFmpeg libraries", codec)
	}
	return ffmpeg.NewRawDecoder(name, 1, "", 0)
}

// Hardware reports whether the decoder is currently using hardware acceleration.
func (d *Decoder) Hardware() bool { return d.dec != nil && d.dec.HWDevice != "" }

// Flush drops buffered frames inside the decoder (e.g. after packet loss
// before feeding a fresh keyframe). Hardware frames the caller holds stay
// as they are.
func (d *Decoder) Flush() {
	if !d.closed && d.dec != nil {
		d.pending = nil
		d.dec.Flush()
	}
}

// Decode feeds one access unit and returns the decoded picture as an
// *image.RGBA, or (nil, nil) if no picture is ready yet.
func (d *Decoder) Decode(unit []byte) (*image.RGBA, error) {
	if d.closed {
		return nil, errors.New("codec: decoder is closed")
	}
	if len(unit) == 0 {
		return nil, nil
	}
	img, err := d.decodeOnceRGBA(unit)
	if err != nil && d.dec.HWDevice != "" {
		if fbErr := d.fallbackToSoftware(); fbErr == nil {
			return d.decodeOnceRGBA(unit)
		}
	}
	return img, err
}

func (d *Decoder) decodeOnceRGBA(unit []byte) (*image.RGBA, error) {
	defer d.pkt.Unref()
	defer d.frame.Unref()
	src, ok, err := d.decodePrepared(unit)
	if !ok {
		return nil, err
	}
	return d.toRGBA(src)
}

// DecodeNV12 feeds one access unit and returns the decoded picture as NV12
// planes, or (nil, nil) if no picture is ready yet. It skips Decode's
// conversion to RGBA, for a caller that converts YUV on the GPU: a picture
// decoded as NV12, as hardware decoders and 8-bit 4:2:0 streams give, is
// only copied out, and other formats are repacked to NV12 (10-bit pictures
// reduced to 8 bits, without tone mapping). The samples keep the stream's
// color range and matrix, which the Frame's Color reports: limited-range
// BT.709 for an Encoder's streams.
//
// The returned Frame owns its memory: Data holds the Y plane with Stride
// Width, and UV the interleaved chroma plane of (Height+1)/2 rows, with
// UVStride Width rounded up to even. DecodeNV12Into reuses a Frame instead.
func (d *Decoder) DecodeNV12(unit []byte) (*Frame, error) {
	f := new(Frame)
	ok, err := d.DecodeNV12Into(unit, f)
	if !ok {
		return nil, err
	}
	return f, nil
}

// DecodeNV12Into is DecodeNV12 decoding into dst, the caller's, and reports
// whether it filled dst: false with a nil error means no picture is ready
// yet, and dst is as it was.
//
// It writes into dst's own planes where they are large enough, so a caller
// passing the same Frame again allocates planes only as the picture's size
// grows, and may pass the zero Frame first:
//
//   - Stride and UVStride are kept where they hold a row, Width bytes for Y
//     and Width rounded up to even for UV, so a caller may ask for padded
//     rows, such as those of a texture upload. Shorter ones, and 0, become
//     exactly a row.
//   - Data and UV are written into where their length, not their capacity,
//     is at least Stride*Height and UVStride*((Height+1)/2) bytes, and
//     keep it when longer; bytes between and after the rows are left alone.
//     Shorter ones are replaced by new slices, which tells a caller with
//     memory of its own that the picture did not go there.
//
// The rest of dst is overwritten. The decoder keeps no reference to dst.
func (d *Decoder) DecodeNV12Into(unit []byte, dst *Frame) (bool, error) {
	if d.closed {
		return false, errors.New("codec: decoder is closed")
	}
	if len(unit) == 0 {
		return false, nil
	}
	ok, err := d.decodeOnceNV12(unit, dst)
	if err != nil && d.dec.HWDevice != "" {
		// Hardware decode failed: fall back to software and retry this unit.
		if fbErr := d.fallbackToSoftware(); fbErr == nil {
			return d.decodeOnceNV12(unit, dst)
		}
	}
	return ok, err
}

func (d *Decoder) decodeOnceNV12(unit []byte, dst *Frame) (bool, error) {
	defer d.pkt.Unref()
	defer d.frame.Unref()
	src, ok, err := d.decodePrepared(unit)
	if !ok {
		return false, err
	}
	if err := d.toNV12(dst, src); err != nil {
		return false, err
	}
	return true, nil
}

// decodePrepared decodes unit (or reuses the pending picture) and transfers a
// hardware picture to memory when needed.
func (d *Decoder) decodePrepared(unit []byte) (*ffmpeg.Frame, bool, error) {
	if d.isPending(unit) {
		d.pending = nil
	} else if ok, err := d.receive(unit); !ok {
		return nil, false, err
	}
	src := d.frame
	if d.frame.Hardware() {
		if err := d.transfer(); err != nil {
			return nil, false, err
		}
		src = d.swFrame
	}
	return src, true, nil
}

// isPending reports whether unit's picture waits in d.frame, as
// DecodeHardware left it.
func (d *Decoder) isPending(unit []byte) bool {
	return d.pending != nil && bytes.Equal(d.pkt.Data(), unit)
}

// receive decodes unit into d.frame, and reports whether it gave a picture.
// Where the hardware device does not take the stream, the platform's next
// one that does replaces it.
func (d *Decoder) receive(unit []byte) (bool, error) {
	ok, err := d.feed(unit)
	// FFmpeg decodes H.264 and HEVC in memory where the device refuses them;
	// another device can only take over at a keyframe.
	refused := err != nil || ok && !d.frame.Hardware() && d.frame.Key()
	if refused && d.dec.HWDevice != "" && d.nextDevice() {
		return true, nil
	}
	return ok, err
}

// nextDevice replaces the decoder with one on the first device not tried
// yet that decodes the unit in d.pkt to NV12 or P010, and puts that picture
// in d.frame. Without one, it reports false and leaves both as they are.
func (d *Decoder) nextDevice() bool {
	frames := 0
	if d.held != nil {
		frames = d.held.limit
	}
	for len(d.next) > 0 {
		hw := d.next[0]
		d.next = d.next[1:]
		dec := openHardwareDecoder(d.codec, hw, frames)
		if dec == nil {
			continue
		}
		f := ffmpeg.NewFrame()
		took := f != nil && dec.Send(d.pkt) == nil && dec.Receive(f) == nil
		if took {
			// Other formats are rare enough to stay as they were, in memory:
			// DecodeHardware may still hand out what follows them.
			_, took = gpuframe.Depth(f)
		}
		if took {
			d.frame.Unref()
			f.MoveTo(d.frame)
			dec, d.dec = d.dec, dec
		}
		if f != nil {
			f.Free()
		}
		dec.Close()
		if took {
			return true
		}
	}
	return false
}

// feed decodes unit into d.frame with the decoder as it is, and reports
// whether it gave a picture.
func (d *Decoder) feed(unit []byte) (bool, error) {
	d.pending = nil
	if err := d.pkt.SetData(unit); err != nil {
		return false, err
	}
	if err := d.dec.Send(d.pkt); err != nil && !errors.Is(err, ffmpeg.ErrAgain) {
		return false, err
	}
	d.frame.Unref()
	err := d.dec.Receive(d.frame)
	if errors.Is(err, ffmpeg.ErrAgain) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return d.frame.Width() > 0 && d.frame.Height() > 0, nil
}

// surfaceShape is a hardware frame's size and format.
type surfaceShape struct {
	w, h   int
	format int32
}

// transfer copies the hardware picture in d.frame into d.swFrame, whose
// buffers it keeps while the pictures' size and format stay.
func (d *Decoder) transfer() error {
	shape := surfaceShape{d.frame.Width(), d.frame.Height(), d.frame.SoftwareFormat()}
	if d.swFrom != shape {
		d.swFrame.Unref()
	}
	d.swFrom = surfaceShape{}
	if err := d.frame.TransferTo(d.swFrame); err != nil {
		d.swFrame.Unref()
		return err
	}
	d.swFrom = shape
	return nil
}

// toRGBA converts a picture in memory to RGBA.
func (d *Decoder) toRGBA(src *ffmpeg.Frame) (*image.RGBA, error) {
	w, h := src.Width(), src.Height()
	// swscale's threads convert NV12 two rows at a time in slices of the
	// picture, so a slice of an odd number of rows, as 1080 rows in 8 slices
	// give, writes a row past its end: the last slice past the picture. A
	// spare row takes it instead of the Go heap after the pixels.
	stride := w * 4
	pix := make([]byte, stride*(h+1))
	img := &image.RGBA{Pix: pix[: stride*h : stride*h], Stride: stride, Rect: image.Rect(0, 0, w, h)}
	if err := d.scaler.Scale(src, unsafe.Pointer(&pix[0]), stride, w, h); err != nil {
		return nil, err
	}
	runtime.KeepAlive(pix)
	return img, nil
}

// toNV12 copies a picture in memory out into dst as NV12, repacking it
// first when it is in another format.
func (d *Decoder) toNV12(dst *Frame, src *ffmpeg.Frame) error {
	w, h := src.Width(), src.Height()
	pic := src
	if src.Format() != d.nv12Fmt {
		if d.nv12.Width() != w || d.nv12.Height() != h || d.nv12.Format() != d.nv12Fmt {
			if err := d.nv12.AllocBuffer(w, h, d.nv12Fmt); err != nil {
				return err
			}
		}
		// The same color description on both sides keeps swscale to
		// repacking the samples.
		d.nv12.CopyColor(src)
		if err := d.nv12Scaler.Convert(d.nv12, src); err != nil {
			return err
		}
		pic = d.nv12
	}
	rowUV, rowsUV := (w+1)/2*2, (h+1)/2
	stride, uvStride := max(dst.Stride, w), max(dst.UVStride, rowUV)
	y, uv := dst.Data, dst.UV
	sizeY, sizeUV := stride*h, uvStride*rowsUV
	switch shortY, shortUV := len(y) < sizeY, len(uv) < sizeUV; {
	case shortY && shortUV:
		buf := make([]byte, sizeY+sizeUV)
		y, uv = buf[:sizeY:sizeY], buf[sizeY:]
	case shortY:
		y = make([]byte, sizeY)
	case shortUV:
		uv = make([]byte, sizeUV)
	}
	if err := copyOut(y, stride, pic, 0, w, h); err != nil {
		return err
	}
	if err := copyOut(uv, uvStride, pic, 1, rowUV, rowsUV); err != nil {
		return err
	}
	*dst = Frame{
		Format:   NV12,
		Width:    w,
		Height:   h,
		Data:     y,
		Stride:   stride,
		UV:       uv,
		UVStride: uvStride,
		Color:    colorOf(src),
	}
	return nil
}

// copyOut copies rows rows of rowBytes bytes from src's plane into dst,
// whose rows are dstStride bytes apart.
func copyOut(dst []byte, dstStride int, src *ffmpeg.Frame, plane, rowBytes, rows int) error {
	data, stride := src.Plane(plane)
	if data == nil || stride < rowBytes {
		return fmt.Errorf("codec: decoded picture has no NV12 plane %d", plane)
	}
	if rows == 0 || rowBytes == 0 {
		return nil
	}
	srcBytes := unsafe.Slice((*byte)(data), stride*(rows-1)+rowBytes)
	if dstStride == rowBytes && stride == rowBytes {
		copy(dst[:rows*rowBytes], srcBytes)
		return nil
	}
	for r := range rows {
		copy(dst[r*dstStride:r*dstStride+rowBytes], srcBytes[r*stride:r*stride+rowBytes])
	}
	return nil
}

func (d *Decoder) fallbackToSoftware() error {
	sw, err := newSoftwareDecoder(d.codec)
	if err != nil {
		return err
	}
	d.dec.Close()
	d.dec = sw
	d.next = nil
	if d.held != nil {
		d.held.retire()
	}
	return nil
}

// Close releases the decoder and its FFmpeg resources. Hardware frames the
// caller holds stay valid until their Release.
func (d *Decoder) Close() error {
	if d.closed {
		return nil
	}
	d.closed = true
	if d.held != nil {
		d.held.retire()
	}
	d.scaler.Close()
	d.nv12Scaler.Close()
	for _, f := range []**ffmpeg.Frame{&d.nv12, &d.swFrame, &d.frame} {
		if *f != nil {
			(*f).Free()
			*f = nil
		}
	}
	if d.pkt != nil {
		d.pkt.Free()
		d.pkt = nil
	}
	if d.dec != nil {
		d.dec.Close()
		d.dec = nil
	}
	return nil
}
