# Changelog

## [Unreleased]

### Added

- `nsgo-module.yaml` tells NSGo v0.4.0's `nsgo add` to import `player`, the targets the player works on, which `nsgo check` warns an app of, and what an app owes under the LGPL.
- The website, the demo and NSGo Player count their use in Umami, tagged `website`, `demo` and `app`; `nsgo dev` builds and tests send nothing, and NSGo Player's settings turn it off.
- NSGo Player, the first-party desktop app on macOS, Windows and Linux, plays the viewer's video folders through its built-in local files plugin, and other sources through JavaScript or TypeScript plugins with YAML manifests and locales, installed from the latest release of a GitHub repository and updated as newer ones are published, or installed or used where their folder is picked in the settings; its pages, player and dialogs follow the designs in `design/`.
- NSGo Player follows shows on a plugin's account through its `following`, `follow` and `unfollow` exports and the show `video` answers: a Following page by status with a count of shows with new episodes, and a video page following its show and playing the next episode.
- NSGo Player shows every enabled plugin together under one toolbar of Home, Following, Discover, Open, search and the settings, each card marked with its plugin's `icon` and `color`, and filters them to one; Home continues the videos left partway.
- NSGo Player plays in a borderless window of its own that dragging the picture moves and pinning keeps on top, with a slim bar that fades out with the pointer, and shows the comments a plugin's `danmaku` export answers over the picture, by kind, opacity, area, size and speed.
- `player.Player` plays local files and HTTP(S) URLs with sound, on macOS, Windows and Linux, and `player.View` draws its picture with contain, cover or fill, following the stream's rotation.
- `Open` takes `player.Headers` for the HTTP requests of a source and `player.ExternalAudio` for a separate audio source, as DASH sites serve them, kept in sync with the picture.
- Play, pause, stop, fast and exact seeking, stepping one frame forward or backward, rates from 0.25× to 4× keeping the pitch, looping, volume, mute and choosing the audio track.
- The source's information, tracks and chapters, and the state, position and buffered range as NSGo signals.
- `Player.Snapshot` gives the frame showing at the source's size and rotation, or shrunk to a size, from software and hardware decoding.
- Text subtitle tracks and external SRT, WebVTT and ASS files as timed cues.
- PGS, DVD and DVB subtitle tracks and external VobSub files as cues with RGBA bitmaps on the source's canvas and their seek generation; `Player.PictureBounds` and `Cue.Place` put the bitmaps on the picture a view draws.
- HLS and DASH streams, on demand and live, read in Go: `Info.Live` and `Info.Seekable` tell a live stream, `Info.Variants` lists the variants and `Player.SelectVariant` chooses one, or lets the bandwidth choose; HLS segments encrypted with AES-128 decrypt.
- `Player.SetPassthrough` passes AC-3, E-AC-3 and DTS' core undecoded in IEC 61937 bursts to a receiver, through WASAPI's exclusive mode, a hogged CoreAudio device or a PulseAudio sink's passthrough formats, and `Player.AudioOutput` tells what plays and why PCM plays instead: the device, a rate other than 1× or enhanced DTS.
- `PassthroughDTSHD` and `PassthroughTrueHD` pass DTS-HD whole and TrueHD, Atmos and all, on HDMI's 8-channel high bit rate carrier at 192 kHz; where the device takes none, DTS-HD passes its core when `PassthroughDTS` is set, and `AudioOutput` says why.
- Hardware decoding through VideoToolbox, D3D11VA and VAAPI, falling back to software.
- On Windows, Linux and macOS, `player.View` draws D3D11VA, VAAPI and VideoToolbox pictures through NSGo's `gpu` view, imported on the GPU without a copy through memory, still under the app's views: on Windows and Linux a 4K60 clip plays at 5–16% of a core instead of 87–134%.
- HDR10 (PQ) and HLG playback on Windows, Linux and macOS: outputs native linear extended-range HDR (`gpu.ColorSpaceExtendedLinearSRGB`) when the display is in HDR mode and the backend honors it, and tone-maps to SDR (ITU-R BT.2390 with BT.2020-to-BT.709 gamut conversion) on SDR displays, software decoding and snapshots, leaving SDR unchanged. On macOS, HDR pictures from VideoToolbox and software decoding upload from memory to a Metal `gpu` view: a 4K60 HDR10 clip in the demo uses 64–72% of a core instead of about 200%.
- `tools/ffmpeg` builds FFmpeg 9's LGPL shared libraries for each desktop into `dist/ffmpeg`, with libxml2 for DASH and the spdif muxer for passthrough, their licenses, the diff of FFmpeg's source and the source to offer beside an app.
- The libraries and iOS frameworks are published as this repository's release `ffmpeg-9.0.2-3` and declared in the core's `nsgo-natives.yaml` version 2, so `nsgo build`, `nsgo build -run` and `nsgo dev` put them into an app's packages, installers and iOS app, signed and notarized with it, and their notices into its `THIRD_PARTY_NOTICES.txt`; the core's packages name the Linux packages they load, libva, PulseAudio and on `linux_arm64` the system's FFmpeg, for the app's Debian and Arch packages.
- iOS on devices and the arm64 simulator: `tools/ffmpeg` builds the libraries as frameworks with VideoToolbox (`-target ios,ios_simulator`), the loader finds them in the app, and PCM plays through an AudioQueue. A playing player holds the audio session at Playback through `audio.HoldSession`, so the Ring/Silent switch does not silence it. It pauses as an interruption begins and plays again as it ends when iOS allows it, and pauses as headphones are unplugged. With the app's `audio` background mode its sound plays on in the background, the picture decoded again as the app returns; without it, it pauses there.
- `mediafile.CreateVideo` writes MP4, MOV and WebM files from RGBA and NRGBA frames at a fractional frame rate: H.264 or HEVC on the platform's hardware encoders first, ProRes 422 HQ, ProRes 4444 and VP9 with alpha, at a bit rate or a constant quality, with an AAC or Opus track of float32 PCM resampled as needed; `Close` finishes the file at its path and `Abort` leaves none. `mediafile.DecodeAudio` decodes an audio file into float32 PCM at a rate and channel count. The libraries, released as `ffmpeg-9.0.2-3`, add the MOV, MP4 and WebM muxers, the HEVC hardware encoders, ProRes, AAC, and libvpx's VP9 and libopus' Opus encoders (BSD), whose notices ship with them.
- A demo app with its own controls, among them stepping both ways, saving a snapshot, choosing an HLS or DASH stream's quality, bitmap subtitles drawn over the picture and a passthrough switch for AC-3, E-AC-3, DTS, DTS-HD and TrueHD with the output it gives; on a touch screen it keeps out of the system's areas, with 44 pt buttons and a tap on the picture playing or pausing.

### Changed

- The module path is `github.com/nsgo-dev/nsgo-media`, which was `github.com/oneo-me/nsgo-media`; it requires NSGo v0.4.0, and installs with `go get`.

### Removed

- `cmd/nsgo-media` and its `bundle` step: `nsgo build` puts the iOS frameworks in itself. An app with `tool github.com/nsgo-dev/nsgo-media/cmd/nsgo-media` in its go.mod removes it with `go get -tool github.com/nsgo-dev/nsgo-media/cmd/nsgo-media@none` before updating, and drops from its `nsgo.yaml` the `linux.depends` it listed for the core: `libva2`, `libva-drm2`, `libpulse0`, `libva` and `libpulse`.
