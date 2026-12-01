package mediafile

import (
	"fmt"
	"maps"
	"math"
	"runtime"
	"slices"
	"strconv"
	"sync"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// EncoderInfo is a video encoder that opens on this machine.
type EncoderInfo struct {
	// Name is FFmpeg's name for it, such as "hevc_videotoolbox", which VideoStream.Encoder takes.
	Name string
	// Hardware is set when it encodes on a GPU or media engine rather than in software.
	Hardware bool
}

// probed holds what Encoders found for each codec, since opening a hardware encoder can take a device's start-up time.
var probed struct {
	sync.Mutex
	codecs map[string][]EncoderInfo
}

// Encoders are the encoders of codec (H264, HEVC, ProRes, ProRes4444 or VP9) that open on this machine, in the order CreateVideo tries them, hardware first. Each was opened as CreateVideo would at a small size and closed; the first call for a codec does that, and later calls return what it found, so a device that comes or goes later is not seen. An empty list means CreateVideo cannot write the codec here, as HEVC on Linux without VAAPI.
func Encoders(codec string) ([]EncoderInfo, error) {
	switch codec {
	case H264, HEVC, ProRes, ProRes4444, VP9:
	default:
		return nil, fmt.Errorf("mediafile: unknown codec %q; use h264, hevc, prores, prores4444 or vp9", codec)
	}
	if err := ffmpeg.Load(); err != nil {
		return nil, err
	}
	probed.Lock()
	defer probed.Unlock()
	found, ok := probed.codecs[codec]
	if !ok {
		found = probeEncoders(codec)
		if probed.codecs == nil {
			probed.codecs = map[string][]EncoderInfo{}
		}
		probed.codecs[codec] = found
	}
	return slices.Clone(found), nil
}

// probeEncoders opens each of codec's encoders on this platform at 256x256 and 30 fps. An encoder tried in hardware and then in software, as VideoToolbox and Media Foundation are, is listed once, as hardware when that opened.
func probeEncoders(codec string) []EncoderInfo {
	v := VideoStream{Codec: codec, Width: 256, Height: 256}
	rate := ffmpeg.Rational{Num: 30, Den: 1}
	var found []EncoderInfo
	for _, s := range videoEncoders(codec, false) {
		if slices.ContainsFunc(found, func(e EncoderInfo) bool { return e.Name == s.name }) || !ffmpeg.HasEncoder(s.name) {
			continue
		}
		enc, err := s.open(v, rate, 80, true)
		if err != nil {
			continue
		}
		enc.Close()
		found = append(found, EncoderInfo{Name: s.name, Hardware: s.hardware})
	}
	return found
}

// videoSpec is one FFmpeg video encoder and how a file is encoded with it.
type videoSpec struct {
	name     string
	hardware bool
	hwDevice string // a device frames are uploaded to, such as "vaapi"
	hwFormat string
	pixFmt   string
	bFrames  int
	options  map[string]string
	// constQ sets constant quality q (1–100): the options it adds and the
	// encoder's global_quality. Nil when the encoder has no such mode, so
	// a bit rate estimated from q stands in.
	constQ func(q int) (map[string]string, int)
	// rateOptions are added when encoding at a bit rate.
	rateOptions map[string]string
	// noRate marks an encoder whose profile sets its rate, as ProRes'.
	noRate bool
	// tag is the codec tag in MP4 and MOV, such as "hvc1".
	tag string
	// probe has open encode a frame before it counts the encoder as open, for encoders that open but refuse frames.
	probe bool
}

// crf maps quality q (1–100) to a CRF-like scale whose best is 0 and
// worst top: 80 is about x264's 19 on H.264's 0–51.
func crf(q, top int) int {
	return min(top, max(0, int(math.Round(float64(top)*(1-float64(q)/127)))))
}

func crfOption(key string, top int) func(int) (map[string]string, int) {
	return func(q int) (map[string]string, int) {
		return map[string]string{key: strconv.Itoa(crf(q, top))}, 0
	}
}

// globalQuality takes constant quality as the encoder's global_quality,
// on a CRF scale up to top, or q itself when top is 0.
func globalQuality(top int) func(int) (map[string]string, int) {
	return func(q int) (map[string]string, int) {
		if top == 0 {
			return nil, q
		}
		return nil, crf(q, top)
	}
}

// estimateBitrate is the bit rate standing in for quality q where an
// encoder has no constant-quality mode: bits per pixel a frame rising with
// q, about 0.15 at 80 for H.264, less for HEVC and VP9.
func estimateBitrate(codec string, q, w, h int, fps float64) int64 {
	bpp := 0.0019 * float64(q)
	if codec == HEVC || codec == VP9 {
		bpp *= 0.6
	}
	return int64(bpp * float64(w*h) * fps)
}

// videoEncoders are codec's encoders on this platform, hardware first.
func videoEncoders(codec string, alpha bool) []videoSpec {
	switch codec {
	case ProRes, ProRes4444:
		pix, profile := "yuv422p10le", "hq"
		if codec == ProRes4444 {
			pix, profile = "yuv444p10le", "4444"
			if alpha {
				pix = "yuva444p10le"
			}
		}
		return []videoSpec{{name: "prores_ks", pixFmt: pix, noRate: true, options: map[string]string{"profile": profile, "vendor": "apl0"}}}
	case VP9:
		pix := "yuv420p"
		if alpha {
			pix = "yuva420p"
		}
		return []videoSpec{{
			name: "libvpx-vp9", pixFmt: pix,
			options: map[string]string{"deadline": "good", "cpu-used": "3", "row-mt": "1"},
			constQ:  crfOption("crf", 63),
		}}
	case H264, HEVC:
		return hardwareEncoders(codec)
	}
	return nil
}

func hardwareEncoders(codec string) []videoSpec {
	prefix := map[string]string{H264: "h264_", HEVC: "hevc_"}[codec]
	tag := ""
	if codec == HEVC {
		// Apple's players take HEVC tagged hvc1, its parameter sets in
		// the sample description.
		tag = "hvc1"
	}
	// B-frames where every device of the encoder's takes them: HEVC's
	// need newer NVIDIA and AMD chips than H.264's.
	bFrames := 2
	if codec == HEVC {
		bFrames = 0
	}
	var specs []videoSpec
	switch runtime.GOOS {
	case "darwin", "ios":
		// Constant quality is Apple Silicon Macs' alone.
		var q func(int) (map[string]string, int)
		if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
			q = globalQuality(0)
		}
		// FFmpeg delays H.264's decoding timestamps by one frame for its
		// B-frames, but VideoToolbox reorders them two deep, which gives
		// packets decoded after they show; HEVC's are delayed by two.
		vtB := 0
		if codec == HEVC {
			vtB = 2
		}
		specs = []videoSpec{
			{name: prefix + "videotoolbox", hardware: true, pixFmt: "nv12", bFrames: vtB, options: map[string]string{"allow_sw": "0"}, constQ: q},
			{name: prefix + "videotoolbox", pixFmt: "nv12", bFrames: vtB, options: map[string]string{"allow_sw": "1"}, constQ: q},
		}
	case "windows":
		specs = []videoSpec{
			{
				name: prefix + "nvenc", hardware: true, pixFmt: "nv12", bFrames: bFrames,
				options: map[string]string{"preset": "p5", "tune": "hq", "rc": "vbr"},
				constQ:  crfOption("cq", 51),
			},
			{
				name: prefix + "qsv", hardware: true, pixFmt: "nv12", bFrames: 2,
				options: map[string]string{"preset": "medium"},
				constQ:  globalQuality(51),
			},
			{
				name: prefix + "amf", hardware: true, pixFmt: "nv12", bFrames: bFrames,
				options: map[string]string{"usage": "transcoding", "quality": "balanced"},
				constQ: func(q int) (map[string]string, int) {
					qp := strconv.Itoa(crf(q, 51))
					return map[string]string{"rc": "cqp", "qp_i": qp, "qp_p": qp, "qp_b": qp}, 0
				},
				rateOptions: map[string]string{"rc": "vbr_peak"},
			},
			// Media Foundation opens transforms that refuse every frame: on Windows on ARM, the HEVC Video Extension's software encoder opens and then fails ProcessInput on the first frame with E_FAIL. So a frame is encoded before it counts as open, and CreateVideo goes on to the next encoder or ErrNoEncoder.
			{
				name: prefix + "mf", hardware: true, pixFmt: "nv12", probe: true,
				options:     map[string]string{"hw_encoding": "1"},
				constQ:      mfQuality,
				rateOptions: map[string]string{"rate_control": "u_vbr"},
			},
			{
				name: prefix + "mf", pixFmt: "nv12", probe: true,
				options:     map[string]string{"hw_encoding": "0"},
				constQ:      mfQuality,
				rateOptions: map[string]string{"rate_control": "u_vbr"},
			},
		}
	case "linux":
		specs = []videoSpec{{
			name: prefix + "vaapi", hardware: true, hwDevice: "vaapi", hwFormat: "vaapi", pixFmt: "nv12", bFrames: 2,
			constQ: globalQuality(51),
		}}
		if codec == H264 {
			specs = append(specs, videoSpec{
				name: "libopenh264", pixFmt: "yuv420p",
				options: map[string]string{"rc_mode": "bitrate", "allow_skip_frames": "0"},
			})
		}
	}
	for i := range specs {
		// VAAPI's drivers may write parameter sets of their own, unlike
		// the extradata, which hvc1 would keep alone; hev1 keeps them.
		if specs[i].hwDevice != "vaapi" {
			specs[i].tag = tag
		}
	}
	return specs
}

func mfQuality(q int) (map[string]string, int) {
	return map[string]string{"rate_control": "quality", "quality": strconv.Itoa(q)}, 0
}

// encoderOptions are spec's options for quality q or bitrate.
func (s videoSpec) encoderOptions(q int, bitrate int64) (opts map[string]string, globalQ int, rate int64) {
	opts = maps.Clone(s.options)
	if opts == nil {
		opts = map[string]string{}
	}
	if s.noRate {
		return opts, 0, 0
	}
	if bitrate <= 0 && s.constQ != nil {
		extra, gq := s.constQ(q)
		maps.Copy(opts, extra)
		return opts, gq, 0
	}
	maps.Copy(opts, s.rateOptions)
	return opts, 0, bitrate
}

// audioCodec is the audio encoder of a container and its default bit rate
// a channel.
func audioCodec(container string) (name string, perChannel int) {
	switch container {
	case WebM:
		return "libopus", 64_000
	case MP3:
		return "libmp3lame", 96_000
	}
	return "aac", 96_000
}
