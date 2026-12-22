package codec

import (
	"errors"
	"fmt"
	"maps"
	"runtime"
	"sync"
	"unsafe"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// encoderSpec defines one FFmpeg encoder backend and its low-latency defaults.
type encoderSpec struct {
	codec           string
	name            string
	hardware        bool
	hwDevice        string
	hwFormat        string
	pixFmt          string
	options         map[string]string
	reopenOnBitRate bool // true if the encoder reads avctx.bit_rate only as it opens
	// probe encodes a frame before the encoder counts as open: Media
	// Foundation opens transforms that refuse every frame, as Windows on
	// ARM's HEVC Video Extension does.
	probe bool
}

// platformEncoders returns candidate encoders of codec for the current OS,
// ordered with preferred hardware encoders first and software fallback last.
func platformEncoders(codec string) []encoderSpec {
	switch codec {
	case H264:
		return h264Encoders()
	case HEVC, AV1:
		return hevcAV1Encoders(codec)
	}
	return nil
}

func h264Encoders() []encoderSpec {
	switch runtime.GOOS {
	case "darwin", "ios":
		return []encoderSpec{
			{
				codec:           H264,
				name:            "h264_videotoolbox",
				hardware:        true,
				pixFmt:          "nv12",
				reopenOnBitRate: true,
				options: map[string]string{
					"realtime":   "1",
					"prio_speed": "1",
					"allow_sw":   "0",
				},
			},
			{
				codec:           H264,
				name:            "h264_videotoolbox",
				hardware:        false,
				pixFmt:          "nv12",
				reopenOnBitRate: true,
				options: map[string]string{
					"realtime":   "1",
					"prio_speed": "1",
					"allow_sw":   "1",
				},
			},
		}
	case "windows":
		return []encoderSpec{
			{
				codec:    H264,
				name:     "h264_nvenc",
				hardware: true,
				pixFmt:   "nv12",
				options: map[string]string{
					"preset":         "p1",
					"tune":           "ull",
					"zerolatency":    "1",
					"delay":          "0",
					"forced-idr":     "1",
					"repeat-headers": "1",
				},
			},
			{
				codec:    H264,
				name:     "h264_qsv",
				hardware: true,
				pixFmt:   "nv12",
				options: map[string]string{
					"preset":      "veryfast",
					"async_depth": "1",
					"forced_idr":  "1",
				},
			},
			{
				codec:    H264,
				name:     "h264_amf",
				hardware: true,
				pixFmt:   "nv12",
				options: map[string]string{
					"usage":                 "ultralowlatency",
					"quality":               "speed",
					"header_insertion_mode": "idr",
				},
			},
			{
				codec:           H264,
				name:            "h264_mf",
				hardware:        true,
				pixFmt:          "nv12",
				reopenOnBitRate: true,
				options: map[string]string{
					"scenario":     "display_remoting",
					"rate_control": "ld_vbr",
					"hw_encoding":  "1",
				},
			},
			{
				codec:           H264,
				name:            "h264_mf",
				hardware:        false,
				pixFmt:          "nv12",
				reopenOnBitRate: true,
				options: map[string]string{
					"rate_control": "cbr",
					"hw_encoding":  "0",
				},
			},
		}
	case "linux":
		return []encoderSpec{
			{
				codec:           H264,
				name:            "h264_vaapi",
				hardware:        true,
				hwDevice:        "vaapi",
				hwFormat:        "vaapi",
				pixFmt:          "nv12",
				reopenOnBitRate: true,
				options: map[string]string{
					"async_depth": "1",
					"rc_mode":     "CBR",
				},
			},
			{
				codec:           H264,
				name:            "libopenh264",
				hardware:        false,
				pixFmt:          "yuv420p",
				reopenOnBitRate: true,
				options: map[string]string{
					"allow_skip_frames": "0",
					"rc_mode":           "bitrate",
				},
			},
		}
	default:
		return nil
	}
}

// hevcAV1Encoders returns the HEVC or AV1 encoders for the current OS,
// with the same low-latency tuning as H.264's: no B-frames, parameter sets
// or sequence headers on every keyframe, and keyframes on demand. No LGPL
// software encoder of either is bundled, so outside VideoToolbox's software
// mode and Media Foundation's software transforms they need hardware.
func hevcAV1Encoders(codec string) []encoderSpec {
	prefix := codec + "_"
	switch runtime.GOOS {
	case "darwin", "ios":
		// FFmpeg has no AV1 encoder on VideoToolbox.
		if codec != HEVC {
			return nil
		}
		return []encoderSpec{
			{
				codec:           codec,
				name:            "hevc_videotoolbox",
				hardware:        true,
				pixFmt:          "nv12",
				reopenOnBitRate: true,
				options: map[string]string{
					"realtime":   "1",
					"prio_speed": "1",
					"allow_sw":   "0",
				},
			},
			{
				codec:           codec,
				name:            "hevc_videotoolbox",
				hardware:        false,
				pixFmt:          "nv12",
				reopenOnBitRate: true,
				options: map[string]string{
					"realtime":   "1",
					"prio_speed": "1",
					"allow_sw":   "1",
				},
			},
		}
	case "windows":
		// AMF names AV1's keyframe-aligned header insertion "frame".
		headers := "idr"
		if codec == AV1 {
			headers = "frame"
		}
		return []encoderSpec{
			{
				codec:    codec,
				name:     prefix + "nvenc",
				hardware: true,
				pixFmt:   "nv12",
				options: map[string]string{
					"preset":      "p1",
					"tune":        "ull",
					"zerolatency": "1",
					"delay":       "0",
					"forced-idr":  "1",
				},
			},
			{
				codec:    codec,
				name:     prefix + "qsv",
				hardware: true,
				pixFmt:   "nv12",
				options: map[string]string{
					"preset":      "veryfast",
					"async_depth": "1",
					"forced_idr":  "1",
				},
			},
			{
				codec:    codec,
				name:     prefix + "amf",
				hardware: true,
				pixFmt:   "nv12",
				options: map[string]string{
					"usage":                 "ultralowlatency",
					"quality":               "speed",
					"header_insertion_mode": headers,
				},
			},
			{
				codec:           codec,
				name:            prefix + "mf",
				hardware:        true,
				pixFmt:          "nv12",
				reopenOnBitRate: true,
				probe:           true,
				options: map[string]string{
					"scenario":     "display_remoting",
					"rate_control": "ld_vbr",
					"hw_encoding":  "1",
				},
			},
			{
				codec:           codec,
				name:            prefix + "mf",
				hardware:        false,
				pixFmt:          "nv12",
				reopenOnBitRate: true,
				probe:           true,
				options: map[string]string{
					"rate_control": "cbr",
					"hw_encoding":  "0",
				},
			},
		}
	case "linux":
		return []encoderSpec{
			{
				codec:           codec,
				name:            prefix + "vaapi",
				hardware:        true,
				hwDevice:        "vaapi",
				hwFormat:        "vaapi",
				pixFmt:          "nv12",
				reopenOnBitRate: true,
				options: map[string]string{
					"async_depth": "1",
					"rc_mode":     "CBR",
				},
			},
		}
	default:
		return nil
	}
}

func platformHWDecodeDevice() string {
	switch runtime.GOOS {
	case "darwin", "ios":
		return "videotoolbox"
	case "windows":
		return "d3d11va"
	case "linux":
		return "vaapi"
	default:
		return ""
	}
}

// Encoders probes the machine's available video encoders of every codec
// (H264, HEVC, then AV1), each codec's ordered with preferred hardware
// encoders first and software fallbacks after. Each reported encoder has
// been verified to open on the current system.
func Encoders() ([]Capability, error) {
	if err := ffmpeg.Load(); err != nil {
		return nil, err
	}
	var out []Capability
	for _, c := range codecs {
		seenHW := map[string]bool{}
		for _, spec := range platformEncoders(c) {
			if !ffmpeg.HasEncoder(spec.name) {
				continue
			}
			// Avoid listing the same encoder name twice when its hardware mode
			// already succeeded (e.g. h264_videotoolbox or h264_mf).
			if !spec.hardware && seenHW[spec.name] {
				continue
			}
			enc, err := openChecked(spec, 256, 256, 60, 1_000_000)
			if err != nil {
				continue
			}
			enc.Close()
			if spec.hardware {
				seenHW[spec.name] = true
			}
			out = append(out, Capability{
				Codec:    spec.codec,
				Name:     spec.name,
				Hardware: spec.hardware,
			})
		}
	}
	return out, nil
}

// Decoders probes the machine's available video decoders of every codec
// (H264, HEVC, then AV1), each codec's ordered with hardware acceleration
// first and software fallback after. Hardware AV1 decoding is reported only
// when the device decodes a sample keyframe, since many GPUs that decode
// H.264 and HEVC lack it. Software AV1 decoding needs libdav1d or libaom,
// which the bundled libraries leave out.
func Decoders() ([]Capability, error) {
	if err := ffmpeg.Load(); err != nil {
		return nil, err
	}
	var out []Capability
	for _, c := range codecs {
		if hw := platformHWDecodeDevice(); hw != "" && hardwareDecodes(c, hw) {
			out = append(out, Capability{
				Codec:    c,
				Name:     hw,
				Hardware: true,
			})
		}
		if name := softwareDecoder(c); name != "" {
			out = append(out, Capability{
				Codec:    c,
				Name:     name,
				Hardware: false,
			})
		}
	}
	return out, nil
}

// softwareDecoder is the FFmpeg decoder that decodes codec without
// hardware, empty when none is compiled in. FFmpeg's own AV1 decoder only
// drives hardware, so AV1 needs libdav1d or libaom.
func softwareDecoder(codec string) string {
	switch codec {
	case H264, HEVC:
		if ffmpeg.HasDecoder(codec) {
			return codec
		}
	case AV1:
		for _, name := range []string{"libdav1d", "libaom-av1"} {
			if ffmpeg.HasDecoder(name) {
				return name
			}
		}
	}
	return ""
}

// hardwareDecodes reports whether codec decodes on the hardware device hw.
func hardwareDecodes(codec, hw string) bool {
	if !ffmpeg.DecoderSupportsHW(codec, hw) {
		return false
	}
	if codec == AV1 {
		return av1Hardware()
	}
	return true
}

// av1Hardware reports whether the platform's hardware device decodes AV1,
// by decoding av1Probe on it once for the process.
var av1Hardware = sync.OnceValue(func() bool {
	return decodesOnHardware(AV1, platformHWDecodeDevice(), av1Probe)
})

// av1Probe is a 128×128 AV1 keyframe of a grey gradient: a temporal unit of
// low-overhead OBUs, with its sequence header, encoded by libaom's aomenc.
var av1Probe = []byte{
	0x12, 0x00, 0x0a, 0x06, 0x18, 0x19, 0xbf, 0xff, 0x68, 0x02, 0x32, 0x5f,
	0x11, 0x58, 0x01, 0x45, 0x14, 0x51, 0x20, 0x82, 0x40, 0xc1, 0xb7, 0x3c,
	0x90, 0x45, 0xe4, 0xde, 0xe6, 0x38, 0x6b, 0x73, 0x72, 0x0a, 0x38, 0x20,
	0xbf, 0x2d, 0x42, 0x80, 0xa4, 0x5b, 0x95, 0xcf, 0x03, 0xbd, 0x51, 0x07,
	0x23, 0x29, 0xbc, 0xd0, 0xc1, 0x79, 0x38, 0xd7, 0xe9, 0xd7, 0x73, 0xb6,
	0x67, 0x33, 0xba, 0x79, 0xa9, 0x78, 0x4f, 0xae, 0x5e, 0x18, 0x54, 0x7c,
	0x43, 0xe3, 0x55, 0x4b, 0xb8, 0x7f, 0xd7, 0x35, 0xab, 0xb5, 0x29, 0xb3,
	0xfd, 0x3e, 0x2c, 0x6c, 0xe5, 0xf8, 0x9c, 0xb9, 0xef, 0x05, 0xa8, 0xe7,
	0x71, 0xa1, 0x86, 0xff, 0xb8, 0x92, 0x19, 0xe5, 0x03, 0x14, 0x80,
}

// decodesOnHardware reports whether unit decodes to a hardware frame with
// codec's decoder on the device hw.
func decodesOnHardware(codec, hw string, unit []byte) bool {
	dec, err := ffmpeg.NewRawDecoder(codec, 1, hw)
	if err != nil {
		return false
	}
	defer dec.Close()
	pkt, f := ffmpeg.NewPacket(), ffmpeg.NewFrame()
	if pkt == nil || f == nil {
		if pkt != nil {
			pkt.Free()
		}
		if f != nil {
			f.Free()
		}
		return false
	}
	defer pkt.Free()
	defer f.Free()
	if pkt.SetData(unit) != nil {
		return false
	}
	err = dec.Send(pkt)
	pkt.Unref()
	if err != nil {
		return false
	}
	err = dec.Receive(f)
	if errors.Is(err, ffmpeg.ErrAgain) {
		if dec.Send(nil) != nil {
			return false
		}
		err = dec.Receive(f)
	}
	ok := err == nil && f.Hardware()
	f.Unref()
	return ok
}

// openChecked opens spec and, for an encoder whose spec asks for a probe,
// encodes a frame on it first and opens it again, so a transform that
// refuses every frame does not count as open.
func openChecked(spec encoderSpec, w, h, fps int, bitRate int64) (*ffmpeg.Encoder, error) {
	enc, err := openSpec(spec, w, h, fps, bitRate)
	if err != nil || !spec.probe {
		return enc, err
	}
	err = encodeBlack(enc, spec.pixFmt, w, h)
	enc.Close()
	if err != nil {
		return nil, fmt.Errorf("codec: %s refused a frame: %w", spec.name, err)
	}
	return openSpec(spec, w, h, fps, bitRate)
}

// encodeBlack sends enc one black w×h keyframe in pixFmt, a 4:2:0 format.
func encodeBlack(enc *ffmpeg.Encoder, pixFmt string, w, h int) error {
	f, pkt := ffmpeg.NewFrame(), ffmpeg.NewPacket()
	if f == nil || pkt == nil {
		if f != nil {
			f.Free()
		}
		if pkt != nil {
			pkt.Free()
		}
		return errors.New("codec: out of memory")
	}
	defer f.Free()
	defer pkt.Free()
	if err := f.AllocBuffer(w, h, ffmpeg.PixelFormat(pixFmt)); err != nil {
		return err
	}
	for i := range 3 {
		data, stride := f.Plane(i)
		if data == nil {
			break
		}
		rows, fill := h, byte(16)
		if i > 0 {
			rows, fill = (h+1)/2, 128
		}
		plane := unsafe.Slice((*byte)(data), stride*rows)
		for j := range plane {
			plane[j] = fill
		}
	}
	f.SetColor(ffmpeg.ColorSpaceBT709, false)
	f.SetPTS(0)
	f.SetPictType(ffmpeg.PictTypeI)
	if err := enc.Send(f); err != nil {
		return err
	}
	err := enc.Receive(pkt)
	pkt.Unref()
	if err != nil && !errors.Is(err, ffmpeg.ErrAgain) {
		return err
	}
	return nil
}

func openSpec(spec encoderSpec, w, h, fps int, bitRate int64) (*ffmpeg.Encoder, error) {
	opts := make(map[string]string, len(spec.options))
	maps.Copy(opts, spec.options)
	return ffmpeg.NewEncoder(ffmpeg.EncoderConfig{
		Name:       spec.name,
		HWDevice:   spec.hwDevice,
		HWFormat:   spec.hwFormat,
		PixFmt:     spec.pixFmt,
		Width:      w,
		Height:     h,
		FPS:        fps,
		BitRate:    bitRate,
		GOPSize:    fps * 2,
		ColorSpace: ffmpeg.ColorSpaceBT709,
		FullRange:  false,
		Options:    opts,
	})
}
