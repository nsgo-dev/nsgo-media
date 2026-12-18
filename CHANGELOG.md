# Changelog

## [0.2.0] - 2026-12-02

NSGo Media 0.2.0 is the first release under `github.com/nsgo-dev/nsgo-media`: a video player core, file and codec APIs, FFmpeg libraries `nsgo build` ships, and NSGo Player.

### Highlights

- **A player core with the app's own controls.** `player.Player` plays local files, HTTP(S), HLS and DASH with sound, and `player.View` draws its picture under the app's views.
- **Hardware decoding and HDR.** VideoToolbox, D3D11VA and VAAPI pictures draw on the GPU, and HDR10 and HLG play natively or tone-mapped on macOS, Windows, Linux and iOS.
- **Video files.** `mediafile` writes, reads frame-exactly and trims MP4, MOV and WebM files, and writes M4A, AAC and MP3.
- **NSGo Player.** A first-party desktop app plays local folders and other sources through JavaScript or TypeScript plugins.

### Breaking

- Move the module to `github.com/nsgo-dev/nsgo-media` from `github.com/oneo-me/nsgo-media`.
- Remove `cmd/nsgo-media`, as `nsgo build` now ships the FFmpeg libraries itself.

### Added

- Add seeking, frame stepping both ways, rates from 0.25× to 4×, looping, track choice and snapshots.
- Add text subtitles, external SRT, WebVTT and ASS files, and PGS, DVD, DVB and VobSub bitmap subtitles as cues.
- Add HLS and DASH variant choice with `Player.SelectVariant`, live streams and AES-128 decryption.
- Add `player.Headers` and `player.ExternalAudio` for sources that need headers or a separate audio track.
- Add AC-3, E-AC-3, DTS, DTS-HD and TrueHD passthrough with `Player.SetPassthrough`.
- Add iOS playback with background audio and audio session handling.
- Add `mediafile.Encoders`, `mediafile.ErrNoEncoder` and `VideoWriter.Size` for recorders.
- Add `mediafile.DecodeAudio` to decode an audio file into float32 PCM.
- Add the `codec` package for low-latency H.264 encoding and decoding.
- Add `nsgo-module.yaml`, so `nsgo add` imports `player` and shows the LGPL duties.
- Add usage statistics to the demo and NSGo Player, which NSGo Player's settings turn off.

### Changed

- Require NSGo 0.4.0.
- Publish the FFmpeg 9.0.2 libraries as releases that `nsgo build`, `nsgo dev` and `nsgo build -run` put into apps.
