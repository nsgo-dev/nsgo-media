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

It runs on macOS with Xcode and Go alone. Every download is pinned with its SHA-256 in `tools/ffmpeg/pinned.go` and kept in the work directory (`-work`, by default the user cache's `nsgo-media/ffmpeg`).

| Target | Compiler | Hardware decoding | Video encoders | Run-time needs |
| --- | --- | --- | --- | --- |
| `macos_arm64`, `macos_x64` | Xcode's clang | VideoToolbox | `h264_videotoolbox`, `hevc_videotoolbox` | macOS 11 |
| `ios` (devices), `ios_simulator` (arm64) | Xcode's clang | VideoToolbox | `h264_videotoolbox`, `hevc_videotoolbox` | iOS 15 |
| `windows_x64` | Zig, MinGW with the UCRT | D3D11VA, DXVA2 | `h264_`/`hevc_` `nvenc`, `qsv`, `amf`, `mf` | Windows 10 |
| `windows_arm64` | Zig, MinGW with the UCRT | D3D11VA, DXVA2 | `h264_mf`, `hevc_mf` | Windows 10 |
| `linux_x64`, `linux_arm64` | Zig, glibc 2.34 | VAAPI | `h264_vaapi`, `hevc_vaapi`, `libopenh264` | glibc 2.34 and `libva.so.2`, `libva-drm.so.2` |

Every target also has `prores_ks`, `libvpx-vp9`, `aac`, `libopus` and `libmp3lame`.

- The tool runs itself as the compiler, archiver, `pkg-config` and `readelf` configure calls (`-as`), so it adapts MinGW's linker flags to Zig's and answers only for the pinned dependencies (`libva` from Debian 12's packages for the target's architecture, `libxml2`, `ffnvcodec`, `libvpl`, `openh264`, `libvpx`, `opus`). Nothing on the build host is detected (`--disable-autodetect`).
- The ARM64 targets are cross-compiled on the Mac like the x64 ones, with Zig's `aarch64-windows-gnu` and `aarch64-linux-gnu.2.34`, and keep x64's decoders and encoders where ARM64 has the API: D3D11VA, DXVA2 and Media Foundation on Windows, VAAPI and OpenH264 (with its NEON assembly) on Linux. NVENC, QSV and AMF are x64's alone, as Windows on ARM has no NVIDIA, Intel or AMD GPU, so `windows_arm64` has neither their headers nor `libvpl`; its hardware H.264 and HEVC encoder is Media Foundation's, which falls back to Microsoft's software one.
- Only LGPL 2.1 parts are configured: every demuxer, parser and decoder, the encoders listed above, the file protocol, the audio filters rate changes use, the spdif muxer, which wraps passthrough audio in IEC 61937 bursts, and the MOV, MP4, M4A (`ipod`), WebM, ADTS and MP3 muxers `mediafile` writes. There are no other encoders (and never GPL encoders such as x264 or x265), other muxers, devices or network protocols; HTTP(S) is read in Go through a custom `AVIOContext`, so no TLS library is linked. zlib is linked statically on Windows and Linux.
- libvpx 1.17.0 (BSD 3-Clause), built with its VP9 encoder alone, and libopus 1.5.2 (BSD 3-Clause), whose encoder FFmpeg's own experimental Opus one would stand in for, are linked statically into libavcodec on every target; their decoders are left out for FFmpeg's own. LAME 3.100 (LGPL 2.0 or later), FFmpeg's only LGPL MP3 encoder, is linked statically into libavcodec too, unchanged and without its decoder or frontend, so its source is the libraries' as well; its 2015 `config.sub` takes Apple's arm64 as `aarch64-apple-darwin`. libvpx builds Apple's arm64 targets as its generic arm64 one, which compiles with Xcode's clang as given.
- On `windows_x64`, `nv-codec-headers` (MIT) and `AMF` headers (MIT) are header-only and load the vendor drivers at run time; Intel's `libvpl` dispatcher (MIT) is linked statically into `libavcodec` and loads the system's VPL runtime. On both Windows targets `h264_mf` uses Windows Media Foundation and encodes even without a GPU. On Linux, Cisco's `openh264` (BSD 2-Clause) is linked statically into `libavcodec` as the software fallback when VAAPI is unavailable.
- libxml2 (MIT), which the DASH demuxer parses manifests with, is built in its smallest configuration and linked statically into libavformat on every target, adding about 1 MB. Its `xmlCleanupParser` is made a no-op: the DASH demuxer calls it after each manifest, and it would free the library's state under another player parsing.
- One line of FFmpeg is patched (`ffmpegPatches` in `build.go`): an interrupted `dash_read_packet` returns `AVERROR_EXIT`, where it returned 0 with no packet and `av_read_frame` called it again without end, so a seek or `Close` during a DASH read hung.
- Each archive, `ffmpeg-<version>-<target>.zip`, holds the six libraries under their run-time names (`libavutil.61.dylib`, `avutil-61.dll`, `libavutil.so.61`) and the notices the licenses ask to ship with them: `COPYING.LGPLv2.1`, `COPYING.libxml2`, `COPYING.libvpx`, `COPYING.opus`, `COPYING.lame`, `COPYING.libvpl` (`windows_x64`), `COPYING.openh264` (Linux), `ffmpeg.patch` (the patch as a unified diff, headed by who changed the file, when and why) and `BUILD.txt` with the sources, the changes and the configure line. `dist/ffmpeg/source` gets FFmpeg's and LAME's release tarballs and `ffmpeg.patch`, the libraries' complete source.
- macOS libraries have `@rpath` install names and an `@loader_path` run path; Linux ones a `$ORIGIN` run path, so each finds its siblings wherever they are.
- iOS loads native code only from frameworks, so an iOS archive holds six frameworks instead, `libavutil.framework/libavutil` and so on, each with an `Info.plist` for its platform: install names `@rpath/libavutil.framework/libavutil`, the libraries they link renamed to match, and an `@loader_path/..` run path. They are unsigned, as the app's signing signs them. Their host tools, such as swscale's assembly generator, build for the Mac, so `SDKROOT` is not set for iOS.

## Adaptive streams

The HLS and DASH demuxers open playlists, segments and keys themselves, and only by URLs of a protocol FFmpeg has. So the core gives FFmpeg every HTTP(S) URL as a path under `/nsgo-media/` (`https://cdn.example/a.m3u8` becomes `/nsgo-media/https/cdn.example/a.m3u8`), which it takes for a file and resolves relative references against, and its `io_open` and `io_close2` hand each one back to Go. Go rewrites every manifest it serves so that absolute and root-relative references are such paths, downloads segments with their byte ranges, decrypts AES-128, and measures the bandwidth. Libraries without libxml2, such as Homebrew's, play HLS but not DASH.

## Publishing

The libraries and iOS frameworks are published as a release of this repository, whose tag is `releaseTag` in `tools/ffmpeg/natives.go` (`ffmpeg-9.0.2-5`), and declared in `internal/ffmpeg/library/nsgo-natives.yaml`, version 2, for NSGo's tool ([native libraries](https://github.com/nsgo-dev/nsgo/blob/main/docs/public/en/native-libraries.md)). After building every target, `-natives` writes from the archives in `dist/ffmpeg`:

- `dist/ffmpeg/release`, the release's assets: each desktop target's six libraries as `<target>-<file>` and each iOS target's six framework binaries as `<target>-<name>` (`ios-libavutil`), as NSGo's tool downloads libraries rather than archives and writes a framework's `Info.plist` itself, every archive, and FFmpeg's and LAME's release tarballs with `ffmpeg.patch`, the libraries' complete source.
- The manifest, giving each library of `macos_arm64`, `macos_x64`, `windows_x64`, `windows_arm64`, `linux_x64` and `linux_arm64`, and each framework of `ios` and `ios_simulator`, its URL in the release, its SHA-256 and its notices, which it copies from the archives into `internal/ffmpeg/library/notices`: `COPYING.LGPLv2.1` and the target's `NOTICE-BUILD.txt` for every library, `COPYING.libxml2` and `NOTICE-ffmpeg.patch` for libavformat, `COPYING.libvpx`, `COPYING.opus` and `COPYING.lame` for libavcodec, `COPYING.libvpl` for `windows_x64`'s libavcodec, and `COPYING.openh264` for Linux' libavcodec. NSGo's tool takes a file named `COPYING` for a license it must recognize and one named `NOTICE` for a notice beside it. `tvos` and `tvos_simulator` declare none.
- The manifest's `linux`, the Debian and Arch packages an app's Linux packages depend on: libva on both architectures. `internal/audioout/nsgo-natives.yaml`, written by hand, adds PulseAudio's client library on both.

The FFmpeg libraries workflow (`.github/workflows/ffmpeg.yml`) publishes them. It runs on a push to `main` that changes `tools/ffmpeg` or `internal/ffmpeg/library`, and by hand, and asks `-check` about release `releaseTag`:

- Published with the manifest's SHA-256s: it stops.
- Missing, or incomplete because a run broke off: it builds each target on a macOS runner, with the downloads cached by `pinned.go`, loads the cross-compiled ARM64 libraries on `windows-11-arm` and `ubuntu-24.04-arm` runners, where the binding's and `mediafile`'s tests and the demo's play a file with them, runs `-natives`, creates the release on `main`'s commit with `--latest=false` and the title `FFmpeg 9.0.2 libraries (<n>)`, or uploads every file again over an incomplete one or a draft a broken-off run left, and checks it. Re-running it never uploads over a release that already holds its build, nor over a complete one with other SHA-256s. When the manifest it wrote differs from `main`'s, it pushes it to the branch `ffmpeg/<tag>`, starts `iOS packaging` on that branch, as a push Actions makes starts no workflows, and opens a pull request. Where the repository does not let Actions open pull requests ("Allow GitHub Actions to create and approve pull requests" is off), the run's summary links to one; the checks already run on the branch show on it either way.
- Complete but with other SHA-256s or another tag in the manifest: it fails, and never rebuilds, as nothing replaces a published release's assets.

So a new release is `releaseTag` raised on `main` with whatever changed in the build; until the pull request is merged, the manifest names the previous release, which `-check` and the manifest's test report. Before `iOS packaging` builds, its `FFmpeg release` job runs `-check` and fails with what to do when the release is unpublished, incomplete or not the manifest's, instead of a download's 404, on a pull request that changes `internal/ffmpeg/library` and on a run by hand, as the FFmpeg libraries workflow's on its manifest branch. On `main` and on a pull request that leaves the manifest as `main` has, the job warns instead and the simulator build is skipped: between a new release tag and its manifest pull request the release is the FFmpeg libraries workflow's to publish, and that workflow fails on its own when it cannot. Run locally, `-check` reads `GITHUB_TOKEN` or `GH_TOKEN` when set.

Publishing from a Mac is still possible, with a build of every target, `-natives` and then:

```sh
gh release create ffmpeg-9.0.2-5 dist/ffmpeg/release/* --latest=false --title "FFmpeg 9.0.2 libraries (5)"
```

A release's assets never change: libraries built again, for a new version, flag or patch, or published for another target, go out under the next tag, and the manifest is written again and committed with it. A test checks that the manifest declares the libraries and frameworks of `releaseTag`.

## Packaging an app

`nsgo build` of an app importing the core downloads the target's libraries the manifest declares, checks their SHA-256 and keeps them in the user cache's `nsgo/natives`. It puts them into a macOS app's `Contents/Frameworks`, joining both architectures with `lipo` for `macos_universal`, beside a Windows or Linux executable, or into an iOS app's `Frameworks` as `libavutil.framework` and so on, and signs them before the app, so its disk image, installers, IPA and notarization hold them. The notices go into the app's `THIRD_PARTY_NOTICES.txt` and `core.ThirdPartyNotices()`. NSGo's license policy warns of their LGPL as copyleft; an app with `licenses.copyleft: error` adds `github.com/nsgo-dev/nsgo-media` to `licenses.allow`.

- `nsgo dev`, `nsgo build -run`, and `nsgo test` with a `-target`, put them in too, on iOS as on desktops; `nsgo test` without one, as `go run` and `go test`, puts none in. `NSGO_MEDIA_FFMPEG` still comes first, so a checkout runs with libraries it built by naming their directory, such as an unpacked archive of `dist/ffmpeg`.
- An iOS simulator build signs the frameworks ad hoc; a device build signs them with the app's identity when `sign.profile` signs the app.
- The app's Debian and Arch packages depend on the packages the manifests' `linux` names; the AppImage takes nothing from them.
- A target NSGo's manifest does not cover packages nothing from it: Android and the web.
- `nsgo-module.yaml` lists the targets of the table above, which a test keeps in step, and a short form of the duties below, so `nsgo add` shows them before writing anything and `nsgo check` warns of a target it lacks, such as Android.

### What an app that ships them owes

The libraries are LGPL 2.1, so an app, closed or not, ships them only as replaceable shared libraries, as `nsgo build` puts them, with their notices, which `THIRD_PARTY_NOTICES.txt` holds, and besides:

- Offers their source: the files of `dist/ffmpeg/source`, which the release holds too (`ffmpeg-9.0.2.tar.xz`, `lame-3.100.tar.gz` and `ffmpeg.patch`), beside the app's downloads on a server it controls, for as long as it distributes that build, or shipped with the app. The LGPL 2.1 asks for the source from the place the app is downloaded from, so a link to this repository's release does not settle it.
- Says in its about box or documentation that it uses libraries of the FFmpeg project under the LGPL 2.1, with LAME linked into them, and where their source is; an about box can show `core.ThirdPartyNotices()`.
- Allows, in any license terms it has, changing the libraries and the reverse engineering needed to debug them, and claims no FFmpeg trademark.
- Keeps LAME's LGPL and the BSD notices of libvpx and libopus, which `nsgo build` ships with the libraries, and the MIT ones of libxml2 and, on Windows, libvpl.
- Settles codec patents itself, for the H.264, HEVC and AAC encoders as for the decoders; the LGPL grants none.
- On iOS, ships them as the separate dynamic frameworks `nsgo build` puts in, never linked into the executable. Whether an App Store app's signing and terms let users replace them is the app's own question; the LGPL does not answer it.

## Binding

`internal/ffmpeg` names the majors of FFmpeg 9 (avutil 61, avcodec 63, avformat 63, avfilter 12, swscale 10, swresample 7) and refuses others, as fields move only between majors. `layout.go` holds the offsets of the fields it reads, which `-layout` dumps with clang from the pinned headers for LP64 and Windows' LLP64 and refuses to write where they differ. Enum values it can look up by name, such as pixel formats, it looks up at run time.

The libraries load from the first of: the directory `NSGO_MEDIA_FFMPEG` names, the app bundle's `Contents/Frameworks` on macOS, the executable's directory, then the system's FFmpeg (Homebrew's prefixes on macOS, the loader's search elsewhere). On iOS they load from the frameworks in `NSGO_MEDIA_FFMPEG`, which tests on the simulator use, or in the app's `Frameworks`, and nowhere else.
