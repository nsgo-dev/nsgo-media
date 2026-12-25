# NSGo Media architecture

NSGo Media is a Go module that NSGo apps import. A player reads a source with FFmpeg on its own workers, decodes audio into the system's output and video into frames a view draws at the display's pace. The app owns every control and reads the player's state as NSGo signals. Beside the player, `codec` and `mediafile` lend the same FFmpeg to other NSGo apps and modules. The [roadmap](https://github.com/nsgo-dev/nsgo-media/issues/2) orders what remains.

## Code map

| Package | Responsibility |
| --- | --- |
| `player` | The public player API: a `Player`, its commands, its state as signals, tracks and cues, and `View`, which draws its picture, through a `gpu` view where pictures stay on the GPU |
| `codec` | The public low-latency codec API: H.264, HEVC, AV1 and VP8 access units without B-frames from BGRA or NV12 frames and back, or into the hardware decoder's own frames for a `gpu` view to import, probing the machine's encoders and decoders, and Opus packets from PCM and back |
| `mediafile` | The public file API: writing MP4, MOV, WebM, M4A, AAC and MP3 files, reading a video file's exact picture at a time, trimming without re-encoding, and decoding audio to PCM |
| `internal/ffmpeg` | The binding of FFmpeg's C API through purego, checked against the library's version as it loads |
| `internal/ffmpeg/library` | Finding the FFmpeg libraries, and the `nsgo-natives.yaml` that declares the published libraries for `nsgo build` |
| `internal/pipeline` | Sources, HLS and DASH read in Go, demuxing, bounded queues, decoders and their hardware fallback, hardware pictures shared with views, stepping history, snapshots and the clock |
| `internal/gpuframe` | Sharing hardware decoders' pictures with a GPU device for `internal/pipeline` and `codec`: CVPixelBuffers, shared D3D11 textures and DMA-BUFs |
| `internal/audioout` | Audio output: CoreAudio on macOS, WASAPI on Windows, PulseAudio on Linux, each with PCM and IEC 61937 passthrough, and an AudioQueue on iOS |
| `internal/stats` | Counting the demo's and NSGo Player's use in Umami, never from `nsgo dev` builds or tests |
| `tools/ffmpeg` | Building FFmpeg's LGPL shared libraries and iOS frameworks, and preparing the release they are published in |
| `examples/demo` | A player app with its own controls, showing how an app drives the core |
| `app` | [NSGo Player](docs/architecture/app.md), the first-party desktop app on plugins, a Go module of its own |

## Boundaries

- Import only NSGo's public packages, never its `internal/`, so the core works with any NSGo release it supports.
- On iOS leave `AVAudioSession` to NSGo: hold it through `audio.HoldSession`, never set its category or activate it, and only observe its notifications.
- Never use cgo or write C. FFmpeg, audio systems, Direct3D 11 and libva are reached through purego or `syscall`.
- Keep the goroutine on its OS thread while it holds a native lock a thread owns, as PulseAudio's main loop and FFmpeg's D3D11VA device have: Go may otherwise unlock it from another thread.
- Load only the FFmpeg major versions the binding names; refuse others instead of guessing struct layouts.
- Keep FFmpeg's GPL and nonfree components out of the libraries, so apps link the core under the LGPL.
- The reactive graph belongs to NSGo's engine goroutine. Workers reach it only through `Scope.Post`, and never block on it.
- Draw the picture through `core.Image`'s pixel buffers or a `gpu` view, so app views drawn after it sit above it on every desktop. A native child window would cover them on Windows.
- Keep every queue bounded by packets, bytes and frames per player, so a slow consumer stops reading instead of growing memory.
- Make `Close` stop and join every worker before it returns. No callback or signal update follows it.
- Leave the app's look to the app: the core draws only the picture and ships no controls, strings or themes.

## Core flows

**Play a source.** `Open` reads the source on a goroutine of its own, local files through FFmpeg and HTTP(S), HLS and DASH in Go. Demuxer, audio and video decoders run as workers joined by bounded queues, and the audio device's played count is the clock. At every display frame the presenter shows the newest frame due, in memory or on the GPU. See [Playback](docs/architecture/playback.md).

**Seek.** A seek raises the pipeline's generation and flushes the queues; anything of an older generation is dropped wherever it is met, so a stale frame never shows. Stepping, variant changes and hardware fallback reuse this.

**Encode for a stream.** `codec` opens the platform's encoders and decoders tuned for latency: no B-frames, keyframes on demand carrying their parameter sets, and live bit-rate changes. Decoders fall back from hardware to software; on Linux, VAAPI passes a stream it does not decode to NVDEC first. `DecodeHardware` lends a picture where the hardware left it until the caller releases it, a bounded number at once; one it cannot lend, as any of NVDEC's, stays with the decoder, which gives it in memory for the same unit.

**Write or read a file.** `mediafile` writes under a temporary name that becomes the path only when the file is finished, and reads any picture with the same pixels however it is reached. See [Media files](docs/architecture/mediafile.md).

**Ship the libraries.** `tools/ffmpeg` builds the libraries, a release of this repository publishes them, and `internal/ffmpeg/library/nsgo-natives.yaml` declares them, so `nsgo build` puts them into an app. See [FFmpeg libraries](docs/architecture/ffmpeg.md).

## Data and state

The core persists nothing. A player's state lives in memory until `Close`; the app stores positions, history or settings itself. NSGo Player's data is described in [its subject](docs/architecture/app.md#data).

## Open questions

None now.

## Verification

From the repository root, `go tool nsgo check` and `go tool nsgo test` cover every package; `app/` is checked and tested from its own directory.

- Pipeline and player tests decode the clips in [`testdata/`](testdata/README.md) headless, through a silent output paced as a device. HLS and DASH fixtures are served by a local HTTP server.
- Passthrough tests send real AC-3, E-AC-3, DTS, DTS-HD and TrueHD tracks to a mock endpoint and read the bursts back; `internal/audioout`'s test plays a tone on the real device.
- `codec` and `mediafile` tests round-trip every encoder and decoder the machine opens and compare pixels between hardware and software.
- `codec`'s hardware frames are also drawn on the machine's GPU, headless, and their samples compared with the stream's. The GPU that decodes must be the one that draws.
- `GOFLAGS=-tags=nsgowindow go tool nsgo test -target macos -run Window ./codec` draws them in a real window, as `-target linux` does.
- With a `-target`, tests run on that platform with the libraries `nsgo-natives.yaml` declares. Pass `-env NSGO_MEDIA_TESTDATA=$PWD/testdata`, and on the iOS simulator `-env NSGO_MEDIA_FFMPEG=<unpacked ios_simulator archive>`.
- `GOFLAGS=-tags=nsgowindow go tool nsgo test -target macos -run Window ./player` checks the GPU view in a real window. `nsgotest` drives the demo app.
- `TestMeasurePlayback` and the `codec` latency tests measure on a real machine; see [Performance](docs/architecture/performance.md).

Still needing manual review on real hardware:

- A receiver decoding passthrough bursts, a CoreAudio encoded format, E-AC-3's 192 kHz carrier and any device taking the high bit rate.
- How HDR looks on an iPhone's screen, and HDR on an external SDR display on macOS.
- `codec`'s hardware frames on Windows and iOS.
- Encoding on an iPhone; HEVC and AV1 on QSV, AMF, Media Foundation and Windows' NVENC in `codec`; `mediafile.Encoders` and variable-rate writing on Windows and Linux.
- A Developer ID signature and notarization of apps carrying the libraries.

## Subjects

| Document | Read before changing |
| --- | --- |
| [Requirements](docs/architecture/requirements.md) | What the core includes, aims at or leaves out |
| [Playback](docs/architecture/playback.md) | The player's pipeline, clock, presenter, seeking, stepping, variants, passthrough or iOS audio |
| [Media files](docs/architecture/mediafile.md) | `mediafile`'s writing, trimming or reading |
| [Performance](docs/architecture/performance.md) | The presenter, the frame conversion or anything on the per-frame path |
| [FFmpeg libraries](docs/architecture/ffmpeg.md) | The pinned FFmpeg, its configure flags, the binding's majors, packaging or where libraries load from |
| [NSGo Player](docs/architecture/app.md) | The first-party app in `app/` |
| [Plugins](docs/architecture/plugins.md) | NSGo Player's plugin manifest, exports, host object or sandbox |
