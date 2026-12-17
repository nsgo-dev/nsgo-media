// Package codec provides low-latency video and audio encoding, decoding and
// hardware capability probing on top of NSGo Media's bundled FFmpeg
// libraries.
//
// Video encoders handle H.264, HEVC and AV1, configured for interactive
// streaming: no B-frames, low-delay settings, on-demand keyframes with inline
// parameter sets or sequence headers, and dynamic bit-rate updates. Video
// decoders prefer platform hardware acceleration and fall back to software
// automatically, and give pictures as RGBA images or as NV12 planes.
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
)

// codecs are the codecs the package handles, in the order Encoders and
// Decoders report them.
var codecs = []string{H264, HEVC, AV1}

func supported(codec string) bool { return slices.Contains(codecs, codec) }

// PixelFormat identifies the layout of an uncompressed input Frame.
type PixelFormat int

const (
	// BGRA is packed 32-bit BGRA (4 bytes per pixel: B, G, R, A).
	BGRA PixelFormat = iota
	// NV12 is semi-planar 4:2:0 YUV: a full-resolution Y plane followed by
	// a half-resolution interleaved UV plane.
	NV12
)

// String returns the pixel format's name.
func (f PixelFormat) String() string {
	switch f {
	case BGRA:
		return "bgra"
	case NV12:
		return "nv12"
	default:
		return fmt.Sprintf("PixelFormat(%d)", int(f))
	}
}

// Frame is an uncompressed video frame passed to Encoder.Encode or returned
// by Decoder.DecodeNV12.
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
}

// AccessUnit is one encoded video frame: H.264 and HEVC in Annex B format,
// AV1 as a temporal unit of low-overhead OBUs. Keyframes carry inline
// parameter sets (H.264's SPS and PPS, HEVC's VPS, SPS and PPS) or AV1's
// sequence header, so a decoder can recover immediately after dropped frames.
type AccessUnit struct {
	Data     []byte
	Keyframe bool
	PTS      int64
}

// Capability describes an encoder or decoder available on this machine.
type Capability struct {
	// Codec is the standard codec name: H264, HEVC or AV1.
	Codec string
	// Name is the underlying FFmpeg encoder, decoder or hardware device
	// name (e.g. "h264_videotoolbox", "hevc_nvenc", "av1_qsv",
	// "libopenh264", "videotoolbox", "hevc").
	Name string
	// Hardware reports whether the implementation uses hardware acceleration.
	Hardware bool
}
