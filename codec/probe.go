package codec

import (
	"errors"
	"fmt"
	"maps"
	"runtime"
	"strconv"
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
	// cbr gives the encoder a constant bit rate through FFmpeg's options,
	// for those that otherwise let it vary.
	cbr bool
	// threads is the most threads the encoder has, 0 for FFmpeg's choice.
	threads int
}

// platformEncoders returns candidate encoders of codec for the current OS,
// ordered with preferred hardware encoders first and software fallback last.
func platformEncoders(codec string) []encoderSpec {
	switch codec {
	case H264:
		return h264Encoders()
	case HEVC:
		return hevcAV1Encoders(codec)
	case AV1:
		return append(hevcAV1Encoders(codec), libaom)
	case VP8:
		return []encoderSpec{libvpx}
	}
	return nil
}

// nvenc is NVIDIA's encoder of codec, tuned to give each frame's unit at
// once. It takes a new bit rate while it runs, with a keyframe, and writes
// parameter sets or the sequence header on every keyframe by itself.
func nvenc(codec string) encoderSpec {
	return encoderSpec{
		codec:    codec,
		name:     codec + "_nvenc",
		hardware: true,
		pixFmt:   "nv12",
		options: map[string]string{
			"preset":      "p1",
			"tune":        "ull",
			"zerolatency": "1",
			"delay":       "0",
			"forced-idr":  "1",
		},
	}
}

// libvpx is the software VP8 encoder of every platform, with the speed
// WebRTC gives it on desktops.
var libvpx = encoderSpec{
	codec:           VP8,
	name:            "libvpx",
	pixFmt:          "yuv420p",
	reopenOnBitRate: true,
	cbr:             true,
	threads:         4,
	options: map[string]string{
		"deadline":      "realtime",
		"cpu-used":      "-6",
		"lag-in-frames": "0",
	},
}

// libaom is the software AV1 encoder, which the libraries lack on iOS. As
// tuned for screens it keeps text sharp at the same rate, and gives up
// little on a camera's pictures. libaom can change its rate while it runs,
// but FFmpeg 9.1's avcodec_encode_reconfigure crashes, so it starts anew.
var libaom = encoderSpec{
	codec:           AV1,
	name:            "libaom-av1",
	pixFmt:          "yuv420p",
	reopenOnBitRate: true,
	cbr:             true,
	threads:         4,
	options: map[string]string{
		"usage":         "realtime",
		"lag-in-frames": "0",
		"row-mt":        "1",
		"aq-mode":       "3",
		// FFmpeg's own tile-columns fails for pictures too narrow for two.
		"aom-params": "cpu-used=10:tune-content=screen:tile-columns=1",
	},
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
			nvenc(H264),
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
		// NVENC gives a frame sooner than VAAPI and takes a new bit rate
		// without starting anew, and costs next to nothing to try without
		// NVIDIA's driver.
		return []encoderSpec{
			nvenc(H264),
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
// or sequence headers on every keyframe, and keyframes on demand. Outside
// VideoToolbox's software mode and Media Foundation's software transforms
// they need hardware: no LGPL software HEVC encoder is bundled, and AV1's
// is libaom.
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
			nvenc(codec),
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
		// In H.264's order.
		return []encoderSpec{
			nvenc(codec),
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

// hardwareDecodeDevices are the platform's device types that decode, in the
// order they are tried.
func hardwareDecodeDevices() []string {
	switch runtime.GOOS {
	case "darwin", "ios":
		return []string{"videotoolbox"}
	case "windows":
		return []string{"d3d11va"}
	case "linux":
		return []string{"vaapi", "cuda"}
	}
	return nil
}

// Encoders probes the machine's available video encoders of every codec
// (H264, HEVC, AV1, then VP8), each codec's ordered with preferred hardware
// encoders first and software fallbacks after. Each reported encoder has
// been verified to open on the current system, which takes a few tenths of a
// second on every call where there is an NVIDIA GPU.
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
// (H264, HEVC, AV1, then VP8), each codec's ordered with hardware acceleration
// first and software fallback after. Hardware AV1 decoding, and any on
// NVIDIA's NVDEC (cuda), is reported only when the device decodes a sample
// keyframe, since GPUs differ in the codecs they decode. A device is asked
// once for the process.
func Decoders() ([]Capability, error) {
	if err := ffmpeg.Load(); err != nil {
		return nil, err
	}
	var out []Capability
	for _, c := range codecs {
		for _, hw := range hardwareDecodeDevices() {
			if hardwareDecodes(c, hw) {
				out = append(out, Capability{
					Codec:    c,
					Name:     hw,
					Hardware: true,
				})
			}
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
// drives hardware, so AV1 needs libdav1d, or libaom in other builds.
func softwareDecoder(codec string) string {
	switch codec {
	case H264, HEVC, VP8:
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

// needsSample reports whether only decoding a sample tells that the device
// hw decodes codec: opening the device does for the others.
func needsSample(codec, hw string) bool { return codec == AV1 || codec == VP8 || hw == "cuda" }

// hardwareDecodes reports whether codec decodes on the hardware device hw.
// VP8, which has no sample, never does here: not every GPU takes it, and
// software decodes it.
func hardwareDecodes(codec, hw string) bool {
	if !needsSample(codec, hw) {
		return ffmpeg.DecoderSupportsHW(codec, hw)
	}
	if samples[codec] == nil {
		return false
	}
	once, _ := sampled.LoadOrStore([2]string{codec, hw}, sync.OnceValue(func() bool {
		return decodesOnHardware(codec, hw, samples[codec])
	}))
	return once.(func() bool)()
}

// sampled holds whether a device decoded a codec's sample, a func() bool
// for each pair of codec and device asked, which decodes it once.
var sampled sync.Map

// samples are the keyframes hardwareDecodes decodes.
var samples = map[string][]byte{H264: h264Probe, HEVC: hevcProbe, AV1: av1Probe}

// h264Probe is a 160×160 grey H.264 keyframe with its parameter sets,
// encoded by OpenH264.
var h264Probe = []byte{
	0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0xc0, 0x0c, 0x8c, 0x68, 0x28, 0x54,
	0x9a, 0x81, 0x01, 0x00, 0x83, 0xc2, 0x21, 0x1a, 0x80, 0x00, 0x00, 0x00,
	0x01, 0x68, 0xce, 0x3c, 0x80, 0x00, 0x00, 0x00, 0x01, 0x65, 0xb8, 0x00,
	0x04, 0x04, 0x39, 0x39, 0x39, 0x39, 0x39, 0x39, 0x39, 0x39, 0x39, 0x39,
	0x3a, 0xeb, 0xae, 0xba, 0xeb, 0xae, 0xba, 0xeb, 0xae, 0xba, 0xeb, 0xae,
	0xba, 0xeb, 0xae, 0xba, 0xeb, 0xae, 0xba, 0xeb, 0xae, 0xba, 0xeb, 0xae,
	0xba, 0xeb, 0xae, 0xba, 0xeb, 0xae, 0xba, 0xeb, 0xae, 0xba, 0xeb, 0xae,
	0xba, 0xeb, 0xae, 0xba, 0xeb, 0xae, 0xba, 0xeb, 0xae, 0xba, 0xeb, 0xae,
	0xba, 0xeb, 0xae, 0xba, 0xeb, 0xae, 0xba, 0xeb, 0xae, 0xba, 0xeb, 0xae,
	0xba, 0xeb, 0xae, 0xba, 0xeb, 0xae, 0xba, 0xeb, 0xc0,
}

// hevcProbe is a 160×160 grey HEVC keyframe with its parameter sets, encoded
// by NVENC.
var hevcProbe = []byte{
	0x00, 0x00, 0x00, 0x01, 0x40, 0x01, 0x0c, 0x01, 0xff, 0xff, 0x01, 0x60,
	0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00,
	0x3c, 0x97, 0x02, 0x40, 0x00, 0x00, 0x00, 0x01, 0x42, 0x01, 0x01, 0x01,
	0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03,
	0x00, 0x3c, 0xa0, 0x14, 0x20, 0x28, 0x59, 0x65, 0xd2, 0x90, 0x84, 0x64,
	0x5d, 0x50, 0xc0, 0x5a, 0x81, 0x01, 0x00, 0x82, 0x00, 0x00, 0x03, 0x00,
	0x02, 0x00, 0x00, 0x03, 0x00, 0x78, 0xc0, 0x0b, 0xbc, 0xa2, 0x00, 0xea,
	0x40, 0x07, 0x53, 0x08, 0x00, 0x00, 0x00, 0x01, 0x44, 0x01, 0xc1, 0xf7,
	0xc0, 0xcc, 0x90, 0x00, 0x00, 0x00, 0x01, 0x4e, 0x01, 0x01, 0x03, 0x00,
	0x00, 0x03, 0x02, 0x80, 0x00, 0x00, 0x00, 0x01, 0x26, 0x01, 0xaf, 0x09,
	0x60, 0xf2, 0x7e, 0x57, 0x8a, 0xe2, 0x62, 0x9e, 0x28, 0x00, 0x00, 0x03,
	0x00, 0x00, 0x03, 0x00, 0x05, 0xb4,
}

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
	dec, err := ffmpeg.NewRawDecoder(codec, 1, hw, 0)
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
	if spec.cbr {
		// The rate as the minimum makes it constant, with a buffer of a
		// second that starts half full, as a keyframe may take that much.
		opts["minrate"] = strconv.FormatInt(bitRate, 10)
		opts["rc_init_occupancy"] = strconv.FormatInt(min(bitRate, 1<<30)/2, 10)
	}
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
		ColorSpace: colorSpace(spec.codec),
		FullRange:  false,
		Threads:    min(spec.threads, runtime.NumCPU()),
		Options:    opts,
	})
}
