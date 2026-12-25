// Package codec provides low-latency video and audio encoding, decoding and
// hardware capability probing on top of NSGo Media's bundled FFmpeg
// libraries.
//
// Video encoders handle H.264, HEVC, AV1 and VP8, configured for interactive
// streaming: no B-frames, low-delay settings, on-demand keyframes with inline
// parameter sets or sequence headers, and dynamic bit-rate updates. Video
// decoders prefer platform hardware acceleration and fall back to software
// automatically, and give pictures as RGBA images, as NV12 planes or, with
// DecodeHardware, as the hardware decoder's own frames, for NSGo's
// gpu.Device.ImportTexture to draw without a copy through memory.
//
// AudioEncoder and AudioDecoder carry interleaved float32 or int16 PCM
// through Opus in libopus' restricted low-delay mode, in frames of 2.5 to
// 60 ms.
package codec

import (
	"fmt"
	"slices"
)

// Codec names match FFmpeg's short codec names, for use in capability
// negotiation handshakes.
const (
	H264 = "h264"
	HEVC = "hevc"
	AV1  = "av1"
	VP8  = "vp8"
)

// codecs are the codecs the package handles, in the order Encoders and
// Decoders report them.
var codecs = []string{H264, HEVC, AV1, VP8}

func supported(codec string) bool { return slices.Contains(codecs, codec) }

// PixelFormat identifies the layout of an uncompressed picture.
type PixelFormat int

const (
	// BGRA is packed 32-bit BGRA (4 bytes per pixel: B, G, R, A).
	BGRA PixelFormat = iota
	// NV12 is semi-planar 4:2:0 YUV: a full-resolution Y plane followed by
	// a half-resolution interleaved UV plane.
	NV12
	// P010 is NV12 with 16-bit little-endian samples holding 10 bits in
	// their high bits. Only a HardwareFrame has it; Encoder takes none.
	P010
)

// String returns the pixel format's name.
func (f PixelFormat) String() string {
	switch f {
	case BGRA:
		return "bgra"
	case NV12:
		return "nv12"
	case P010:
		return "p010"
	default:
		return fmt.Sprintf("PixelFormat(%d)", int(f))
	}
}

// Frame is an uncompressed video frame passed to Encoder.Encode or returned
// or filled by Decoder.DecodeNV12 and Decoder.DecodeNV12Into.
type Frame struct {
	Format PixelFormat
	Width  int
	Height int
	// Data holds BGRA pixels or, for NV12, the Y plane (and optionally the
	// interleaved UV plane immediately after Stride*Height when UV is nil).
	Data []byte
	// Stride is the byte stride of Data rows. When zero, it defaults to
	// Width*4 for BGRA and Width for NV12.
	Stride int
	// UV optionally holds the NV12 interleaved chroma plane separately from
	// Data. Ignored for BGRA.
	UV []byte
	// UVStride is the byte stride of UV rows. When zero, it defaults to
	// Stride (or Width).
	UVStride int
	// Color is what a decoded picture's stream says of its color. Encoder
	// ignores it: it takes NV12 as limited-range BT.709, or BT.601 for VP8,
	// whose streams stand for nothing else.
	Color Color
}

// AccessUnit is one encoded video frame: H.264 and HEVC in Annex B format,
// AV1 as a temporal unit of low-overhead OBUs, VP8 as a frame of RFC 6386.
// Keyframes carry inline parameter sets (H.264's SPS and PPS, HEVC's VPS, SPS
// and PPS), AV1's sequence header or VP8's frame header, so a decoder can
// recover immediately after dropped frames.
type AccessUnit struct {
	Data     []byte
	Keyframe bool
	PTS      int64
}

// Capability describes an encoder or decoder available on this machine.
type Capability struct {
	// Codec is the standard codec name: H264, HEVC, AV1 or VP8.
	Codec string
	// Name is the underlying FFmpeg encoder, decoder or hardware device
	// name (e.g. "h264_videotoolbox", "hevc_nvenc", "av1_qsv",
	// "libopenh264", "libvpx", "videotoolbox", "hevc", "libdav1d").
	Name string
	// Hardware reports whether the implementation uses hardware acceleration.
	Hardware bool
}
