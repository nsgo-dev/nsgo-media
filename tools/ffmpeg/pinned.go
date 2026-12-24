package main

import "runtime"

// FFmpegVersion is the FFmpeg release the libraries are built from. The
// binding in internal/ffmpeg names the library majors it carries.
const FFmpegVersion = "9.1"

// download is a pinned file: fetched once into the work directory and
// checked against its SHA-256 before use.
type download struct {
	name   string
	url    string
	sha256 string
}

var (
	ffmpegSource = download{
		name:   "ffmpeg-" + FFmpegVersion + ".tar.xz",
		url:    "https://ffmpeg.org/releases/ffmpeg-" + FFmpegVersion + ".tar.xz",
		sha256: "1a4d394ae63d190a526cd052eb4415c156b5c5e2df37efab41a7de0b8fde2433",
	}
	// nasm assembles FFmpeg's x86 code for macOS x64, Windows and Linux.
	nasmSource = download{
		name:   "nasm-3.01.tar.xz",
		url:    "https://www.nasm.us/pub/nasm/releasebuilds/3.01/nasm-3.01.tar.xz",
		sha256: "b7324cbe86e767b65f26f467ed8b12ad80e124e3ccb89076855c98e43a9eddd4",
	}
	// zlib is linked statically into Windows' and Linux' libraries, where
	// the system has none to link against; macOS uses the SDK's.
	zlibSource = download{
		name:   "zlib-1.3.1.tar.gz",
		url:    "https://github.com/madler/zlib/releases/download/v1.3.1/zlib-1.3.1.tar.gz",
		sha256: "9a93b2b7dfdac77ceba5a558a580e74667dd6fede4585b91eefb60f03b72df23",
	}
	// libxml2 parses DASH manifests. It is linked statically into
	// every target's libavformat.
	libxml2Source = download{
		name:   "libxml2-2.15.4.tar.xz",
		url:    "https://download.gnome.org/sources/libxml2/2.15/libxml2-2.15.4.tar.xz",
		sha256: "98087fd181d9070724f3fbc65c7377db03038eb92bd882374daff44940138821",
	}
	// libva's headers and libraries are what Linux' libraries link VAAPI
	// against, by FFmpeg's arch; at run time the system's libva.so.2 is loaded.
	libvaPackages = map[string][]download{"x86_64": {
		{
			name:   "libva-dev_2.17.0-1_amd64.deb",
			url:    "https://deb.debian.org/debian/pool/main/libv/libva/libva-dev_2.17.0-1_amd64.deb",
			sha256: "ea3ecdc7f01eb4519701ad17616dbd3e1afb28745d61f11f5af4d26bf6f7db4d",
		},
		{
			name:   "libva2_2.17.0-1_amd64.deb",
			url:    "https://deb.debian.org/debian/pool/main/libv/libva/libva2_2.17.0-1_amd64.deb",
			sha256: "e6acf0c4071c01df7c35d18a97768047294dc43d252caae9ccddc1e507456695",
		},
		{
			name:   "libva-drm2_2.17.0-1_amd64.deb",
			url:    "https://deb.debian.org/debian/pool/main/libv/libva/libva-drm2_2.17.0-1_amd64.deb",
			sha256: "dc0a0cadbdc001df3d89855d8054aacb332a731f98c7741ce580492b0e01e605",
		},
	}, "arm64": {
		{
			name:   "libva-dev_2.17.0-1_arm64.deb",
			url:    "https://deb.debian.org/debian/pool/main/libv/libva/libva-dev_2.17.0-1_arm64.deb",
			sha256: "b19b4b761a3291da54d7687287359a7147964246ade283939fc8a6e76fb6dc79",
		},
		{
			name:   "libva2_2.17.0-1_arm64.deb",
			url:    "https://deb.debian.org/debian/pool/main/libv/libva/libva2_2.17.0-1_arm64.deb",
			sha256: "b737136a783067f8f202115ed820d955aea16b95a6f06c406cc4305f99d20d3e",
		},
		{
			name:   "libva-drm2_2.17.0-1_arm64.deb",
			url:    "https://deb.debian.org/debian/pool/main/libv/libva/libva-drm2_2.17.0-1_arm64.deb",
			sha256: "dd1c3981a81171f3886f14b56e2c13cb879111109e5b1e3e786c26641ab2cc2f",
		},
	}}
	// nv-codec-headers are FFmpeg's MIT headers for loading NVIDIA's driver
	// at run time: NVENC on Windows x64, NVENC and NVDEC on Linux. This
	// version needs driver 530.41 on Linux and 531.61 on Windows.
	nvCodecHeadersSource = download{
		name:   "nv-codec-headers-12.1.14.1.tar.gz",
		url:    "https://github.com/FFmpeg/nv-codec-headers/archive/refs/tags/n12.1.14.1.tar.gz",
		sha256: "f40c8a27417eb2688412da32985e382e811196311c4d103d1fcaafad2876cfc1",
	}
	// AMF headers (MIT) let FFmpeg dynamically load AMD's AMF runtime on
	// Windows.
	amfHeadersSource = download{
		name:   "AMF-headers-v1.5.3.tar.gz",
		url:    "https://github.com/GPUOpen-LibrariesAndSDKs/AMF/releases/download/v1.5.3/AMF-headers-v1.5.3.tar.gz",
		sha256: "0f521ad98041f8001147cded4a660127f18b1c27a801a5cd691bda1fa48381be",
	}
	// libvpl (MIT) is Intel's dispatcher for QSV, linked statically into
	// Windows' libavcodec; at run time it loads the system's VPL runtime.
	libvplSource = download{
		name:   "libvpl-2.17.0.tar.gz",
		url:    "https://github.com/intel/libvpl/archive/refs/tags/v2.17.0.tar.gz",
		sha256: "4de3e2faf1e8307fb282e4a43f443191810f6a6b0a484fffa7995ba1c814c6ec",
	}
	// openh264 (BSD-2-Clause) is linked statically into Linux' libavcodec
	// as the software H.264 encoder when VAAPI is unavailable.
	openh264Source = download{
		name:   "openh264-2.7.0.tar.gz",
		url:    "https://github.com/cisco/openh264/archive/refs/tags/v2.7.0.tar.gz",
		sha256: "5178775c8b440073e70920e97d195efff721c0e56d0a78cc82c919e95d54924d",
	}
	// libvpx (BSD 3-Clause) is linked statically into every target's
	// libavcodec as the VP8 and VP9 encoders.
	libvpxSource = download{
		name:   "libvpx-1.17.0.tar.gz",
		url:    "https://github.com/webmproject/libvpx/archive/refs/tags/v1.17.0.tar.gz",
		sha256: "1020f184046187baa2985dbde38e0691f49c44088bca7a1842b0236c6081dc0a",
	}
	// libopus (BSD 3-Clause) is linked statically into every target's
	// libavcodec as the Opus encoder; FFmpeg's own is experimental.
	opusSource = download{
		name:   "opus-1.5.2.tar.gz",
		url:    "https://github.com/xiph/opus/releases/download/v1.5.2/opus-1.5.2.tar.gz",
		sha256: "65c1d2f78b9f2fb20082c38cbe47c951ad5839345876e46941612ee87f9a7ce1",
	}
	// LAME (LGPL 2.0 or later) is linked statically into every target's
	// libavcodec as the MP3 encoder, so its source ships beside FFmpeg's.
	lameSource = download{
		name:   "lame-3.100.tar.gz",
		url:    "https://downloads.sourceforge.net/project/lame/lame/3.100/lame-3.100.tar.gz",
		sha256: "ddfe36cab873794038ae2c1210557ad34857a4b6bdc515785d1da9e175b1da1e",
	}
	// dav1d (BSD 2-Clause, AOM Patent License 1.0) is linked statically
	// into every target's libavcodec as the software AV1 decoder.
	dav1dSource = download{
		name:   "dav1d-1.5.5.tar.xz",
		url:    "https://downloads.videolan.org/pub/videolan/dav1d/1.5.5/dav1d-1.5.5.tar.xz",
		sha256: "ca96b1d0ba3f01f55de7231d775892b64994ba061aaeeaaa4f662a390b3abf9e",
	}
	// libaom (BSD 2-Clause, AOM Patent License 1.0) is linked statically
	// into every desktop target's libavcodec as the software AV1 encoder.
	libaomSource = download{
		name:   "libaom-3.15.3.tar.gz",
		url:    "https://storage.googleapis.com/aom-releases/libaom-3.15.3.tar.gz",
		sha256: "12c01dc731ed7b5a999e28120b45bf58a002ba3435a4ba2cfbc1e084a27c9c04",
	}
)

const cmakeVersion = "4.5.2"

// cmakeToolchain is the CMake that configures libaom on this host.
func cmakeToolchain() download {
	host, sum := "macos-universal", "55d0cc30ab949dfa074a84cce5b90b45554ed035e032cd6470bc8dae09e86778"
	switch {
	case runtime.GOOS == "linux" && runtime.GOARCH == "arm64":
		host, sum = "linux-aarch64", "293b43e1be5c99147cdbe5eac3b217991df9da70657f45f04bf017d809faf553"
	case runtime.GOOS == "linux":
		host, sum = "linux-x86_64", "0a00a79ae6bf9f829d9b88a9b1a770db7a5d6fc188cc18cdec698916ec9c257a"
	}
	name := "cmake-" + cmakeVersion + "-" + host + ".tar.gz"
	return download{name: name, url: "https://github.com/Kitware/CMake/releases/download/v" + cmakeVersion + "/" + name, sha256: sum}
}

const zigVersion = "0.17.1"

// zigToolchain is the Zig that cross-compiles Windows and Linux on this host.
func zigToolchain() download {
	sums := map[string]string{
		"x86_64-macos":  "9af07b20319fbd0c92ee46ad23e81d6a782b1aaea2cfb8dcbff35f1d2c7ddbb7",
		"aarch64-macos": "75f1bc7a1e9852f17ec9a0c1895f767c4ec56d46bc8a834920eece1d0359dd8d",
		"x86_64-linux":  "3581863e3cbcfd0fce0efc682ce7e9e93da96668a977791d356a26d2a7e9b17a",
		"aarch64-linux": "a1546d5646eb184437918d6635ca6b762a0e889eac09cef720ee7a1ed3fe7795",
	}
	host := "aarch64"
	if runtime.GOARCH == "amd64" {
		host = "x86_64"
	}
	if runtime.GOOS == "linux" {
		host += "-linux"
	} else {
		host += "-macos"
	}
	name := "zig-" + host + "-" + zigVersion + ".tar.xz"
	return download{name: name, url: "https://ziglang.org/download/" + zigVersion + "/" + name, sha256: sums[host]}
}
