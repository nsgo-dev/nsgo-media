package main

import "slices"

// target is one platform the libraries are built for.
type target struct {
	name string
	os   string // darwin (macOS and iOS), windows or linux
	arch string // FFmpeg's: arm64 or x86_64
	// sdk is the Xcode SDK an Apple target builds with; a device or
	// simulator SDK makes an iOS target, whose libraries are frameworks.
	sdk string
	// zig is Zig's target triple; empty builds with Xcode's clang.
	zig string
	// flags are what this target adds to commonFlags.
	flags []string
}

var targets = []target{
	{name: "macos_arm64", os: "darwin", arch: "arm64", sdk: "macosx", flags: macFlags},
	{name: "macos_x64", os: "darwin", arch: "x86_64", sdk: "macosx", flags: macFlags},
	// iOS loads native code only from frameworks, so each library is one,
	// as NSGo's iOS targets name them: devices and the arm64 simulator.
	{name: "ios", os: "darwin", arch: "arm64", sdk: "iphoneos", flags: macFlags},
	{name: "ios_simulator", os: "darwin", arch: "arm64", sdk: "iphonesimulator", flags: macFlags},
	{name: "windows_x64", os: "windows", arch: "x86_64", zig: "x86_64-windows-gnu", flags: []string{
		"--target-os=mingw32", "--enable-w32threads", "--enable-d3d11va", "--enable-dxva2", "--enable-zlib",
		"--enable-ffnvcodec", "--enable-nvenc", "--enable-encoder=h264_nvenc,hevc_nvenc,av1_nvenc",
		"--enable-libvpl", "--enable-encoder=h264_qsv,hevc_qsv,av1_qsv",
		"--enable-amf", "--enable-encoder=h264_amf,hevc_amf,av1_amf",
		"--enable-mediafoundation", "--enable-encoder=h264_mf,hevc_mf,av1_mf",
	}},
	// Windows on ARM has no NVIDIA, Intel or AMD encoder, so NVENC, QSV and AMF are x64's alone; D3D11VA, DXVA2 and Media Foundation are the same.
	{name: "windows_arm64", os: "windows", arch: "arm64", zig: "aarch64-windows-gnu", flags: []string{
		"--target-os=mingw32", "--enable-w32threads", "--enable-d3d11va", "--enable-dxva2", "--enable-zlib",
		"--enable-mediafoundation", "--enable-encoder=h264_mf,hevc_mf,av1_mf",
	}},
	// glibc 2.34 is Ubuntu 22.04's, Debian 12's and RHEL 9's floor.
	{name: "linux_x64", os: "linux", arch: "x86_64", zig: "x86_64-linux-gnu.2.34", flags: linuxFlags},
	{name: "linux_arm64", os: "linux", arch: "arm64", zig: "aarch64-linux-gnu.2.34", flags: linuxFlags},
}

var linuxFlags = []string{
	"--target-os=linux", "--enable-pthreads", "--enable-vaapi", "--enable-zlib",
	"--enable-encoder=h264_vaapi,hevc_vaapi,av1_vaapi",
	"--enable-ffnvcodec", "--enable-nvenc", "--enable-nvdec", "--enable-encoder=h264_nvenc,hevc_nvenc,av1_nvenc",
	"--enable-libopenh264", "--enable-encoder=libopenh264",
}

var allTargets = func() []string {
	var names []string
	for _, t := range targets {
		names = append(names, t.name)
	}
	return names
}()

func targetByName(name string) (target, bool) {
	for _, t := range targets {
		if t.name == name {
			return t, true
		}
	}
	return target{}, false
}

// macOSMin is the oldest macOS the libraries run on, iOSMin the oldest
// iOS, NSGo's own.
const (
	macOSMin = "11.0"
	iOSMin   = "15.0"
)

// gnuArch is t's CPU as GNU triples and Debian's multiarch paths name it: aarch64 or x86_64.
func (t target) gnuArch() string {
	if t.arch == "arm64" {
		return "aarch64"
	}
	return t.arch
}

// aom tells whether t's libavcodec links libaom's AV1 encoder. iOS goes
// without: every iPhone encodes H.264 and HEVC in hardware, where AV1 in
// software would add its megabytes to each app and drain the battery.
func (t target) aom() bool { return !t.ios() }

// nvidia tells whether t's libraries load NVIDIA's driver for NVENC.
func (t target) nvidia() bool { return slices.Contains(t.flags, "--enable-ffnvcodec") }

// ios tells an iOS target, whose libraries are frameworks.
func (t target) ios() bool { return t.sdk == "iphoneos" || t.sdk == "iphonesimulator" }

// clangTarget is the triple Xcode's clang compiles an Apple target for.
func (t target) clangTarget() string {
	switch t.sdk {
	case "iphoneos":
		return t.arch + "-apple-ios" + iOSMin
	case "iphonesimulator":
		return t.arch + "-apple-ios" + iOSMin + "-simulator"
	}
	return t.arch + "-apple-macos" + macOSMin
}

// platform is the CFBundleSupportedPlatforms entry of an iOS target's
// frameworks.
func (t target) platform() string {
	if t.sdk == "iphonesimulator" {
		return "iPhoneSimulator"
	}
	return "iPhoneOS"
}

var macFlags = []string{
	"--target-os=darwin", "--enable-pthreads", "--enable-videotoolbox", "--enable-zlib",
	"--enable-encoder=h264_videotoolbox,hevc_videotoolbox",
	"--install-name-dir=@rpath",
}

// commonFlags keep FFmpeg to its LGPL 2.1 parts and to what playback and
// writing video files use: every demuxer, parser and decoder, the file
// protocol (HTTP is read in Go through a custom AVIOContext, so no TLS
// library is linked), libxml2 for the DASH demuxer, the filters audio rate
// changes use, the spdif muxer, which wraps passthrough audio in IEC 61937
// bursts, the MOV, MP4, M4A (ipod), WebM, ADTS and MP3 muxers, and the AAC,
// ProRes, VP8 and VP9 (libvpx), Opus (libopus) and MP3 (LAME) encoders.
// libvpx's and libopus' decoders are left out for FFmpeg's own, while AV1's
// is dav1d, as FFmpeg's own only drives hardware. Nothing is detected from
// the build host.
var commonFlags = []string{
	"--enable-shared", "--disable-static",
	"--disable-gpl", "--disable-nonfree", "--disable-version3",
	"--disable-autodetect",
	"--disable-programs", "--disable-doc", "--disable-debug",
	"--disable-avdevice", "--disable-network", "--disable-iconv", "--enable-libxml2",
	"--disable-encoders", "--enable-encoder=aac,prores_ks,libvpx_vp8,libvpx_vp9,libopus,libmp3lame",
	"--enable-libvpx", "--enable-libopus", "--enable-libmp3lame", "--enable-libdav1d", "--disable-decoder=libvpx_vp8,libvpx_vp9,libopus",
	"--disable-muxers", "--enable-muxer=spdif,mov,mp4,ipod,webm,adts,mp3", "--disable-devices",
	"--disable-protocols", "--enable-protocol=file",
	"--disable-filters", "--enable-filter=abuffer,abuffersink,atempo,aformat,aresample,anull",
}

// aomFlags add libaom's AV1 encoder; its decoder is not built.
var aomFlags = []string{"--enable-libaom", "--enable-encoder=libaom_av1", "--disable-decoder=libaom_av1"}

// libraries are FFmpeg's libraries the binding loads, in dependency order.
var libraries = []string{"avutil", "swresample", "swscale", "avcodec", "avformat", "avfilter"}
