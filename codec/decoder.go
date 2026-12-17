package codec

import (
	"errors"
	"fmt"
	"image"
	"runtime"
	"unsafe"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// DecoderConfig configures a low-latency video decoder.
type DecoderConfig struct {
	// Codec is the stream codec name: H264, HEVC or AV1; defaults to H264
	// when empty.
	Codec string
	// SoftwareOnly skips hardware acceleration and decodes in software.
	SoftwareOnly bool
}

// Decoder decodes video access units into RGBA images ready for an NSGo
// view (core.ImageSource{Pixels: img}), or into NV12 planes for a view that
// converts YUV on the GPU. It prefers hardware decoding and falls back to
// software automatically on failure.
type Decoder struct {
	codec   string
	dec     *ffmpeg.Decoder
	pkt     *ffmpeg.Packet
	frame   *ffmpeg.Frame
	swFrame *ffmpeg.Frame
	scaler  ffmpeg.Scaler

	// nv12 holds a picture of another format converted for DecodeNV12,
	// through its own scaler so Decode and DecodeNV12 may be mixed.
	nv12       *ffmpeg.Frame
	nv12Scaler ffmpeg.Scaler
	nv12Fmt    int32

	closed bool
}

// NewDecoder opens a low-latency video decoder, preferring the platform's
// hardware decoder and falling back to software when unavailable. AV1 has
// no software decoder in the bundled libraries, so it needs hardware that
// decodes it (see Decoders).
func NewDecoder(cfg DecoderConfig) (*Decoder, error) {
	if cfg.Codec == "" {
		cfg.Codec = H264
	}
	if !supported(cfg.Codec) {
		return nil, fmt.Errorf("codec: unsupported codec %q", cfg.Codec)
	}
	if err := ffmpeg.Load(); err != nil {
		return nil, err
	}

	var dec *ffmpeg.Decoder
	var err error
	if !cfg.SoftwareOnly {
		if hw := platformHWDecodeDevice(); hw != "" && (cfg.Codec != AV1 || hardwareDecodes(AV1, hw)) {
			dec, err = ffmpeg.NewRawDecoder(cfg.Codec, 1, hw)
		}
	}
	if dec == nil {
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

	return &Decoder{
		codec:   cfg.Codec,
		dec:     dec,
		pkt:     pkt,
		frame:   frame,
		swFrame: swFrame,
		nv12:    nv12,
		nv12Fmt: ffmpeg.PixelFormat("nv12"),
	}, nil
}

func newSoftwareDecoder(codec string) (*ffmpeg.Decoder, error) {
	name := softwareDecoder(codec)
	if name == "" {
		return nil, fmt.Errorf("codec: no software %s decoder in these FFmpeg libraries", codec)
	}
	return ffmpeg.NewRawDecoder(name, 1, "")
}

// Hardware reports whether the decoder is currently using hardware acceleration.
func (d *Decoder) Hardware() bool { return d.dec != nil && d.dec.HWDevice != "" }

// Flush drops buffered frames inside the decoder (e.g. after packet loss
// before feeding a fresh keyframe).
func (d *Decoder) Flush() {
	if !d.closed && d.dec != nil {
		d.dec.Flush()
	}
}

// Decode feeds one access unit and returns the decoded picture as an
// *image.RGBA, or (nil, nil) if no picture is ready yet.
func (d *Decoder) Decode(unit []byte) (*image.RGBA, error) {
	return decodeWith(d, unit, d.toRGBA)
}

// DecodeNV12 feeds one access unit and returns the decoded picture as NV12
// planes, or (nil, nil) if no picture is ready yet. It skips Decode's
// conversion to RGBA, for a caller that converts YUV on the GPU: a picture
// decoded as NV12, as hardware decoders and 8-bit 4:2:0 streams give, is
// only copied out, and other formats are repacked to NV12 (10-bit pictures
// reduced to 8 bits, without tone mapping). The samples keep the stream's
// color range and matrix: limited-range BT.709 for an Encoder's streams.
//
// The returned Frame owns its memory: Data holds the Y plane with Stride
// Width, and UV the interleaved chroma plane of (Height+1)/2 rows, with
// UVStride Width rounded up to even.
func (d *Decoder) DecodeNV12(unit []byte) (*Frame, error) {
	return decodeWith(d, unit, d.toNV12)
}

// decodeWith decodes unit and converts its picture with convert, retrying
// the unit in software when hardware decoding fails.
func decodeWith[T any](d *Decoder, unit []byte, convert func(*ffmpeg.Frame) (*T, error)) (*T, error) {
	if d.closed {
		return nil, errors.New("codec: decoder is closed")
	}
	if len(unit) == 0 {
		return nil, nil
	}
	out, err := decodeOnce(d, unit, convert)
	if err != nil && d.dec.HWDevice != "" {
		// Hardware decode failed: fall back to software and retry this unit.
		if fbErr := d.fallbackToSoftware(); fbErr == nil {
			return decodeOnce(d, unit, convert)
		}
	}
	return out, err
}

func decodeOnce[T any](d *Decoder, unit []byte, convert func(*ffmpeg.Frame) (*T, error)) (*T, error) {
	if err := d.pkt.SetData(unit); err != nil {
		return nil, err
	}
	defer d.pkt.Unref()
	if err := d.dec.Send(d.pkt); err != nil && !errors.Is(err, ffmpeg.ErrAgain) {
		return nil, err
	}
	d.frame.Unref()
	err := d.dec.Receive(d.frame)
	if errors.Is(err, ffmpeg.ErrAgain) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer d.frame.Unref()

	src := d.frame
	if d.frame.Hardware() {
		d.swFrame.Unref()
		if err := d.frame.TransferTo(d.swFrame); err != nil {
			return nil, err
		}
		defer d.swFrame.Unref()
		src = d.swFrame
	}
	if src.Width() <= 0 || src.Height() <= 0 {
		return nil, nil
	}
	return convert(src)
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

// toNV12 copies a picture in memory out as NV12, repacking it first when
// it is in another format.
func (d *Decoder) toNV12(src *ffmpeg.Frame) (*Frame, error) {
	w, h := src.Width(), src.Height()
	pic := src
	if src.Format() != d.nv12Fmt {
		if d.nv12.Width() != w || d.nv12.Height() != h || d.nv12.Format() != d.nv12Fmt {
			if err := d.nv12.AllocBuffer(w, h, d.nv12Fmt); err != nil {
				return nil, err
			}
		}
		// The same color description on both sides keeps swscale to
		// repacking the samples.
		d.nv12.CopyColor(src)
		if err := d.nv12Scaler.Convert(d.nv12, src); err != nil {
			return nil, err
		}
		pic = d.nv12
	}
	uvStride, uvRows := (w+1)/2*2, (h+1)/2
	buf := make([]byte, w*h+uvStride*uvRows)
	y, uv := buf[:w*h:w*h], buf[w*h:]
	if err := copyOut(y, w, pic, 0, w, h); err != nil {
		return nil, err
	}
	if err := copyOut(uv, uvStride, pic, 1, uvStride, uvRows); err != nil {
		return nil, err
	}
	return &Frame{
		Format:   NV12,
		Width:    w,
		Height:   h,
		Data:     y,
		Stride:   w,
		UV:       uv,
		UVStride: uvStride,
	}, nil
}

// copyOut copies rows rows of rowBytes bytes from src's plane into dst,
// whose rows are dstStride bytes apart.
func copyOut(dst []byte, dstStride int, src *ffmpeg.Frame, plane, rowBytes, rows int) error {
	data, stride := src.Plane(plane)
	if data == nil || stride < rowBytes {
		return fmt.Errorf("codec: decoded picture has no NV12 plane %d", plane)
	}
	srcBytes := unsafe.Slice((*byte)(data), stride*(rows-1)+rowBytes)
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
	return nil
}

// Close releases the decoder and its FFmpeg resources.
func (d *Decoder) Close() error {
	if d.closed {
		return nil
	}
	d.closed = true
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
