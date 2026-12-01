// Package mediafile writes video and audio files from frames and PCM, reads
// a video file's pictures at a time, and decodes audio files into PCM, on
// NSGo Media's FFmpeg libraries, so other modules encode and decode media
// without binding FFmpeg themselves.
//
// CreateVideo writes MP4, MOV or WebM: H.264 or HEVC in MP4 and MOV, ProRes and ProRes 4444 in MOV, VP9 in WebM, with an AAC track in MP4 and MOV or an Opus one in WebM. Encoders are tuned for files, with B-frames and lookahead, and the platform's hardware ones come first. Before a file is written, [Encoders] reports which of a codec's encoders open on this machine.
//
// OpenVideo reads the exact picture showing at a time, as RGBA, from any
// file FFmpeg demuxes, with the alpha of ProRes 4444 and of VP9 in WebM.
// It needs no window, and each reader decodes on its caller's goroutine.
//
// CreateAudio writes audio alone: AAC in M4A or ADTS, or MP3.
//
// Trim cuts a span of a video file into MP4 or MOV without re-encoding, frame-exact for players that follow edit lists.
package mediafile

// Containers CreateVideo writes.
const (
	MP4  = "mp4"
	MOV  = "mov"
	WebM = "webm"
)

// Containers CreateAudio writes.
const (
	M4A  = "m4a"  // AAC in MP4
	ADTS = "adts" // AAC in ADTS frames, as .aac files hold it
	MP3  = "mp3"
)

// Video codecs CreateVideo encodes.
const (
	H264       = "h264"
	HEVC       = "hevc"
	ProRes     = "prores"     // ProRes 422 HQ, 10-bit
	ProRes4444 = "prores4444" // ProRes 4444, 10-bit, with alpha when asked
	VP9        = "vp9"
)

// VideoConfig is what CreateVideo writes.
type VideoConfig struct {
	// Container is MP4, MOV or WebM; empty takes it from the path's
	// extension: .mp4 and .m4v, .mov or .webm.
	Container string
	Video     VideoStream
	// Audio, when not nil, adds an audio track of the samples WriteAudio
	// takes; nil writes none.
	Audio *AudioStream
}

// VideoStream is the video track.
type VideoStream struct {
	// Codec is H264, HEVC, ProRes, ProRes4444 or VP9; empty is H264, or
	// VP9 in WebM.
	Codec string
	// Width and Height are the frames' size in pixels, both even.
	Width, Height int
	// RateNum/RateDen is the frame rate, such as 30000/1001; a zero
	// RateDen is 1.
	RateNum, RateDen int
	// Bitrate, when positive, is the target bit rate in bit/s, and
	// Quality is ignored.
	Bitrate int
	// Quality is a constant quality from 1 (smallest) to 100 (best),
	// like a CRF; 0 with no Bitrate is 80. Encoders without a
	// constant-quality mode take a bit rate estimated from it. ProRes
	// ignores both, as its profile sets its rate.
	Quality int
	// Alpha keeps the frames' alpha, which ProRes4444 and VP9 carry.
	Alpha bool
	// Encoder, when not empty, names the FFmpeg encoder to use, such as
	// "h264_videotoolbox" or "libvpx-vp9", instead of trying hardware
	// encoders first.
	Encoder string
}

// PixelFormat is the layout of a Frame's pixels.
type PixelFormat string

// Pixel formats WriteFrame takes, each handed to swscale as it is.
const (
	// BGRA is 4 bytes a pixel, B, G, R and A, with premultiplied alpha as *image.RGBA has it.
	BGRA PixelFormat = "bgra"
	// BGRX is 4 bytes a pixel, B, G, R and a byte that is ignored, as screen capture often gives it; the picture is opaque.
	BGRX PixelFormat = "bgrx"
	// RGBA is 4 bytes a pixel, R, G, B and A, with premultiplied alpha as *image.RGBA has it.
	RGBA PixelFormat = "rgba"
	// NV12 is 4:2:0 YUV in BT.709's limited range: a plane of Y and a plane of interleaved U and V at half the width and height. The picture is opaque.
	NV12 PixelFormat = "nv12"
)

// Frame is a picture in memory for WriteFrame, read in place without converting it in Go.
type Frame struct {
	Format PixelFormat
	// Width and Height are the picture's size in pixels, the video's.
	Width, Height int
	// Data holds the pixels, or NV12's Y plane, followed by its UV plane when UV is nil.
	Data []byte
	// Stride is the bytes from one row of Data to the next, at least a row's; 0 is Width*4, or Width for NV12. Padded rows, as capture APIs give them, need no copy.
	Stride int
	// UV, for NV12, is the UV plane when it is not in Data after Height rows of Y.
	UV []byte
	// UVStride is the bytes from one row of the UV plane to the next; 0 is Stride.
	UVStride int
}

// AudioConfig is what CreateAudio writes.
type AudioConfig struct {
	// Container is M4A, ADTS or MP3; empty takes it from the path's
	// extension: .m4a, .aac or .mp3.
	Container string
	// SampleRate, Channels and Bitrate are as an AudioStream's; MP3 takes
	// 1 or 2 channels.
	SampleRate, Channels, Bitrate int
}

// AudioStream is the audio track: AAC in MP4 and MOV, Opus in WebM.
type AudioStream struct {
	// SampleRate is the rate of the samples WriteAudio takes, such as
	// 48000. A rate the codec does not take is resampled to 48 kHz.
	SampleRate int
	// Channels is the samples' channel count, 1 to 8, in FFmpeg's default
	// layout for it.
	Channels int
	// Bitrate is the bit rate in bit/s; 0 is 96 kbit/s a channel for AAC
	// and MP3, and 64 for Opus.
	Bitrate int
}
