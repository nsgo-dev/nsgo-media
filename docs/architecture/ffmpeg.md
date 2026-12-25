# FFmpeg libraries

`tools/ffmpeg` builds the FFmpeg shared libraries the core loads, and the binding's struct layouts, and prepares the release `nsgo build` downloads the libraries and iOS frameworks from. Read this before changing the pinned version, a configure flag, the binding's majors or how the libraries are packaged.

## Building

```sh
go run ./tools/ffmpeg                                    # every target into dist/ffmpeg
go run ./tools/ffmpeg -target linux_x64                  # one target
go run ./tools/ffmpeg -layout internal/ffmpeg/layout.go  # regenerate the struct layouts
go run ./tools/ffmpeg -natives internal/ffmpeg/library   # the release's files and the manifest
go run ./tools/ffmpeg -check internal/ffmpeg/library     # whether the release holds them as the manifest declares
```

On macOS it needs Xcode and Go alone. On Linux it builds the Windows and Linux targets, and needs Go, `make`, `perl` and binutils, but no compiler. Every download is pinned with its SHA-256 in `tools/ffmpeg/pinned.go` and kept in the work directory (`-work`, by default the user cache's `nsgo-media/ffmpeg`).

| Target | Compiler | Hardware decoding | Video encoders | Run-time needs |
| --- | --- | --- | --- | --- |
| `macos_arm64`, `macos_x64` | Xcode's clang | VideoToolbox | `h264_videotoolbox`, `hevc_videotoolbox`, `libaom-av1` | macOS 11 |
| `ios` (devices), `ios_simulator` (arm64) | Xcode's clang | VideoToolbox | `h264_videotoolbox`, `hevc_videotoolbox` | iOS 15 |
| `windows_x64` | Zig, MinGW with the UCRT | D3D11VA, DXVA2 | `h264_`/`hevc_`/`av1_` `nvenc`, `qsv`, `amf`, `mf`; `libaom-av1` | Windows 10 |
| `windows_arm64` | Zig, MinGW with the UCRT | D3D11VA, DXVA2 | `h264_mf`, `hevc_mf`, `av1_mf`, `libaom-av1` | Windows 10 |
| `linux_x64`, `linux_arm64` | Zig, glibc 2.34 | VAAPI, NVDEC | `h264_`/`hevc_`/`av1_` `vaapi`, `nvenc`; `libopenh264`, `libaom-av1` | glibc 2.34 and `libva.so.2`, `libva-drm.so.2` |

Every target also has the encoders `prores_ks`, `libvpx` (VP8), `libvpx-vp9`, `aac`, `libopus` and `libmp3lame`, and decodes AV1 in software with `libdav1d`; FFmpeg's own `av1` decoder works only through hardware.

- The tool runs itself as the compiler, archiver, `nm`, `pkg-config` and `readelf` the builds call (`-as`). So it adapts MinGW's linker flags to Zig's and answers only for the pinned dependencies; nothing on the build host is detected (`--disable-autodetect`).
- The ARM64 targets are cross-compiled like the x64 ones, keeping x64's decoders and encoders where ARM64 has the API. On Windows, NVENC, QSV and AMF are x64's alone, as Windows on ARM has no NVIDIA, Intel or AMD GPU.
- NVENC and NVDEC load NVIDIA's driver when a codec opens, so the libraries need none to load. The pinned nv-codec-headers set the oldest driver that works: 530.41 on Linux, 531.61 on Windows.
- Only LGPL 2.1 parts are configured: every demuxer, parser and decoder, the encoders above, the file protocol, the audio filters rate changes use, the spdif muxer for passthrough and the muxers `mediafile` writes.
- There are no other encoders (never GPL ones such as x264 or x265), muxers, devices or network protocols. HTTP(S) is read in Go, so no TLS library is linked. zlib is linked statically on Windows and Linux.
- One line of FFmpeg is patched (`ffmpegPatches` in `build.go`): an interrupted `dash_read_packet` returns `AVERROR_EXIT`, where a seek or `Close` during a DASH read hung.

Libraries linked statically into FFmpeg's, each with its license shipped beside them:

| Library | License | Why |
| --- | --- | --- |
| libvpx (VP8 and VP9 encoders only) | BSD 3-Clause | FFmpeg has decoders for both and no encoder |
| libopus (encoder only) | BSD 3-Clause | Opus, where FFmpeg's own encoder is experimental |
| LAME (encoder only, unchanged) | LGPL 2.0 or later | FFmpeg's only LGPL MP3 encoder, so its source ships with the libraries' |
| libxml2 (smallest configuration) | MIT | Parsing DASH manifests; `xmlCleanupParser` is a no-op, as the DASH demuxer calls it under other players parsing |
| dav1d | BSD 2-Clause, AOM Patent License 1.0 | Software AV1 decoding, which FFmpeg lacks |
| libaom (AV1 encoder only, real-time and 8-bit; not on iOS) | BSD 2-Clause, AOM Patent License 1.0; its fastfeat BSD 3-Clause, its vector MIT | Software AV1 encoding |
| Intel's `libvpl` dispatcher (`windows_x64`) | MIT | QSV, loading the system's VPL runtime; AMF is header-only (MIT) |
| nv-codec-headers (`windows_x64`, Linux) | MIT | The loader of NVIDIA's driver, compiled into libavutil and libavcodec |
| Cisco's `openh264` (Linux) | BSD 2-Clause | Software H.264 where no hardware encoder opens |

libaom encodes AV1 rather than SVT-AV1: built for real time only it is about half SVT-AV1's size, and needs a few threads rather than dozens. It could change its bit rate while encoding, but FFmpeg 9.1's `avcodec_encode_reconfigure` crashes with it, so `codec` opens it anew, as it does libvpx, which has no such call. Its cost is CMake, which the tool downloads pinned. iOS has no software AV1 encoder, as VideoToolbox encodes H.264 and HEVC there at a fraction of the power.

- Each archive, `ffmpeg-<version>-<target>.zip`, holds the six libraries under their run-time names, their licenses' notices, `ffmpeg.patch` and `BUILD.txt` with the sources, the changes and the configure line.
- `dist/ffmpeg/source` gets FFmpeg's and LAME's release tarballs and `ffmpeg.patch`, the libraries' complete source.
- macOS libraries have `@rpath` install names and an `@loader_path` run path, Linux ones a `$ORIGIN` run path, so each finds its siblings wherever they are.
- iOS loads native code only from frameworks, so an iOS archive holds six unsigned frameworks instead, which the app's signing signs.

## Adaptive streams

The HLS and DASH demuxers open playlists, segments and keys themselves, and only by URLs of a protocol FFmpeg has. So the core gives FFmpeg every HTTP(S) URL as a path under `/nsgo-media/`, which FFmpeg takes for a file, and its `io_open` and `io_close2` hand each one back to Go.

Go rewrites every manifest it serves so that absolute and root-relative references are such paths, downloads segments with their byte ranges, decrypts AES-128 and measures the bandwidth.

The DASH demuxer seeks well only in numbered segments. So Go lists a representation that is a single file with its index at the head, an MP4's `sidx` or a WebM's `Cues`, as numbered segments of the index's byte ranges. Any other single file, or one from a server that ignores ranges, stays whole: after an end or an interrupted read, a seek downloads all before its target.

Libraries without libxml2, such as Homebrew's, play HLS but not DASH.

## Publishing

The libraries and iOS frameworks are published as a release of this repository, tagged `releaseTag` in `tools/ffmpeg/natives.go`, and declared in `internal/ffmpeg/library/nsgo-natives.yaml` for NSGo's tool ([native libraries](https://github.com/nsgo-dev/nsgo/blob/main/docs/public/en/native-libraries.md)). After building every target, `-natives` writes from the archives in `dist/ffmpeg`:

- `dist/ffmpeg/release`, the release's assets: each library and framework binary on its own, as NSGo's tool downloads libraries rather than archives, every archive, and the libraries' complete source.
- The manifest, giving each library and framework its URL, SHA-256 and notices, copied into `internal/ffmpeg/library/notices`. NSGo's tool takes a file named `COPYING` for a license it must recognize, and one named `NOTICE` or `PATENTS` for a notice beside it.
- The manifest's `linux`, the Debian and Arch packages an app's Linux packages depend on: libva. `internal/audioout/nsgo-natives.yaml` adds PulseAudio's client library.

The FFmpeg libraries workflow (`.github/workflows/ffmpeg.yml`) publishes them on a push to `main` that changes `tools/ffmpeg` or `internal/ffmpeg/library`, and by hand. It asks `-check` about release `releaseTag`:

| Release | What the workflow does |
| --- | --- |
| Published with the manifest's SHA-256s | Stops |
| Missing, or incomplete because a run broke off | Builds every target, tests the ARM64 libraries on ARM64 runners, publishes the release with `--latest=false`, and opens a pull request with the new manifest on the branch `ffmpeg/<tag>` |
| Complete but with other SHA-256s or another tag in the manifest | Fails without rebuilding, as nothing replaces a published release's assets |

So a new release is `releaseTag` raised on `main` with whatever changed in the build. Until its manifest pull request is merged, the manifest names the previous release, which `-check` and the manifest's test report.

`iOS packaging` runs `-check` first. It fails with what to do on a pull request that changes `internal/ffmpeg/library` or a run by hand, and only warns on `main` and other pull requests, where publishing is the FFmpeg libraries workflow's job. Run locally, `-check` reads `GITHUB_TOKEN` or `GH_TOKEN` when set.

Publishing from a Mac is still possible, with a build of every target, `-natives` and then:

```sh
gh release create ffmpeg-9.1-2 dist/ffmpeg/release/* --latest=false --title "FFmpeg 9.1 libraries (2)"
```

A release's assets never change: libraries built again, for a new version, flag or patch, or published for another target, go out under the next tag, and the manifest is written again and committed with it. A test checks that the manifest declares the libraries and frameworks of `releaseTag`.

## Packaging an app

`nsgo build` of an app importing the core downloads the libraries the manifest declares, checks their SHA-256 and signs them into the app's bundle, beside its executable or into its iOS `Frameworks`, with their notices in its `THIRD_PARTY_NOTICES.txt`. The [public guide](../public/en/core/ffmpeg.md#packaging-an-app) tells an app's developer the rest, and [what an app that ships them owes](../public/en/core/ffmpeg.md#what-an-app-that-ships-them-owes) is the one home of the license duties.

- `nsgo dev`, `nsgo build -run`, and `nsgo test` with a `-target`, put them in too; `nsgo test` without one, as `go run` and `go test`, puts none in. `NSGO_MEDIA_FFMPEG` still comes first.
- A target NSGo's manifest does not cover packages nothing from it: Android and the web.
- `nsgo-module.yaml` lists the targets of the table above, which a test keeps in step, and a short form of the duties, so `nsgo add` shows them before writing anything and `nsgo check` warns of a target it lacks.

## Binding

`internal/ffmpeg` names the majors of FFmpeg 9 (avutil 61, avcodec 63, avformat 63, avfilter 12, swscale 10, swresample 7) and refuses others, as fields move only between majors. `layout.go` holds the offsets of the fields it reads, which `-layout` dumps with clang from the pinned headers for LP64 and Windows' LLP64 and refuses to write where they differ. Enum values it can look up by name, such as pixel formats, it looks up at run time.

FFmpeg's Media Foundation wrapper leaves two things out that `codec` needs, and the binding adds them without patching it. It drops the color, so FFmpeg's metadata filters write BT.709 into the keyframes' headers. And it asks for low latency with a type the software H.264 transform refuses, which then encodes four frames at once, so `mfenc_windows.go` asks again, through the transform it finds in FFmpeg's private context. It does so only with the libavcodec version it names: look at `mfenc.c` and update that version with FFmpeg's, or `TestEncodeDecode` fails on Windows.

The libraries load from the first of: the directory `NSGO_MEDIA_FFMPEG` names, the app bundle's `Contents/Frameworks` on macOS, the executable's directory, then the system's FFmpeg (Homebrew's prefixes on macOS, the loader's search elsewhere). On iOS they load from the frameworks in `NSGO_MEDIA_FFMPEG`, which tests on the simulator use, or in the app's `Frameworks`, and nowhere else.
