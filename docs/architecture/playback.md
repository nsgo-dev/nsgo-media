# Playback

How a `player.Player` turns a source into sound and a picture, in `player`, `internal/pipeline` and `internal/audioout`. Read this before changing the pipeline's workers, the clock, the presenter, seeking, stepping, variants or passthrough.

## Open

`Open` starts a goroutine that opens the input, reads its streams and posts the source's information.

- Files go through FFmpeg's file protocol. HTTP(S) is read in Go through a custom `AVIOContext`, with ranged GETs sending the source's headers, so no TLS library is linked.
- An HLS or DASH manifest opens FFmpeg's demuxer for it, whose playlists, segments and keys Go opens with the same headers ([adaptive streams](ffmpeg.md#adaptive-streams)). Each segment downloads ahead of the demuxer into a bounded buffer, timed for the bandwidth estimate.
- An app's own HTTP client carries every request of its source. The core uses a copy without `Timeout`, which would end a body still being read.
- A source with such a client allows FFmpeg no protocol of its own, so nothing goes around the client. FFmpeg would open only a manifest given as external audio by itself, which fails there.
- An external audio source, as DASH serves one, is a second input on the same timeline with its own demuxer, feeding only the audio queue. Each demuxer carries out every seek; the buffered range is the lesser of the inputs.
- Decoders for the chosen tracks start, video on the platform's hardware device first.

## Play

The demuxer fills a bounded packet queue per stream. The audio decoder resamples to the device's format, changes the rate with `atempo` and queues a little sound for the device.

The device's played count is the master clock: each device frame filled is recorded against the media time it plays, eased between the device's updates. Without audio a monotonic clock stands in.

Silence holds that time while playback waits, and passes it at the rate where the audio track has no sound: before it starts, in a gap and after its end while there is a picture left. A track also counts as having none where its input is read 5 s of picture past it. A jump of over 10 s in every track is a break in the timestamps, which the clock follows at once.

The video decoder delivers a frame in one of three forms, chosen per player by what every view can take:

| Form | When |
| --- | --- |
| RGBA in memory, no larger than the largest view needs, HDR tone-mapped (ITU-R BT.2390, BT.2020 to BT.709) | Software decoding, a view that refused an import, and stepping backward |
| A hardware picture on the GPU: a D3D11 texture shared through an NT handle, VAAPI DMA-BUFs, or a VideoToolbox CVPixelBuffer's IOSurface planes | Windows, Linux, macOS and iOS, once every view's GPU device imports them |
| HDR10 or HLG planes in memory (P010), uploaded by the view | macOS and iOS, where a picture is not on the GPU |

Each frame keeps its decoded picture, so a snapshot converts it again at the source's size, the same way.

## Present

At every `RequestAnimationFrame` the presenter starts the clock once the first frame and a little sound are ready, shows the newest frame due and drops late ones. A frame shows a little early, a lead that shifts when two frames fall due in one display frame ([Performance](performance.md#presentation)).

A frame in memory goes into the view's image with a new version, and the previous one returns to the pool a display frame later, after the commit that copied it.

A frame on the GPU leaves the image empty and the `gpu` view under it draws it:

- It requests `gpu.ColorSpaceExtendedLinearSRGB` when the display reports HDR active, and `gpu.ColorSpaceDefault` otherwise.
- It imports or uploads the luma and chroma planes and converts them to RGB in a shader by the frame's matrix and range, turned as the stream is. NSGo creates no 16-bit textures, so an uploaded 10-bit sample goes in as two bytes the shader joins.
- On an extended linear surface HDR outputs unclamped linear light, `1.0` being 203-nit SDR white; on an SDR surface it tone-maps as the RGBA path does, and SDR passes through unchanged.
- It holds the frame until the fence of the last display frame that sampled it.

## Subtitles

The demuxer decodes subtitle packets as it reads them: every text track's into cues kept for the source, and only the chosen bitmap track's into RGBA bitmaps, turned as the picture is, kept within a bounded window of the position.

A bitmap cue ends where the next of its track starts. One whose end is not read yet, as PGS', shows only within the span read without a break since it, so a seek past that span never shows it. A VobSub file's packets stay in memory and decode as they show.

## Variants

An HLS or DASH stream's variants are its video tracks with a bandwidth. Unless the app chose one, the player periodically weighs the highest that fits most of the estimated bandwidth: a lower one is taken at once, a higher one only some time after the last change.

Changing the variant discards the other tracks, plays the variant's own audio when it is muxed with it, and seeks exactly to the position, where the decoders reopen. A live stream that cannot seek starts the new variant where the demuxer reads.

## Seek and step

A seek raises the pipeline's generation, flushes the queues and holds the clock at the target. Packets, frames and samples of an older generation are dropped wherever they are met, so a stale frame never shows. An exact seek drops what decodes before the target; a fast one starts at the keyframe. A hardware decoder that fails gives way to software, and the presenter repeats the seek or step it was in, or seeks to the shown frame.

While paused, a step forward shows the next queued frame. A step backward shows the previous frame from a bounded history of decoded pictures before the shown one. On a miss the decoder seeks to a window before the shown frame and keeps the frames up to it, doubling the window while it holds none.

- Frames are chosen by their decoded timestamps, so variable rates step exactly.
- Steps asked for before the last ones showed add up.
- Resuming after a step backward seeks exactly to the frame shown; seeking and resuming clear the history.

## Passthrough

How an audio track plays is decided at its first packet after it opens or is chosen, and again when the rate leaves or reaches 1× or passthrough changes, which start its sound again from the position.

A track of a codec passthrough is on for, at 1×, closes the PCM device and opens one for its IEC 61937 stream:

| Backend | Device |
| --- | --- |
| WASAPI | Exclusive mode with the codec's format |
| CoreAudio | A hogged device with mixing off and an encoded physical format; only digital outputs list one |
| PulseAudio | A stream of the passthrough encoding through the asynchronous API, which PipeWire answers too |

- DTS-HD and TrueHD take HDMI's high bit rate carrier, 8 channels at 192 kHz (176.4 kHz for 44.1 kHz's family). DTS with an extension in its packet or profile counts as DTS-HD.
- Where opening fails, DTS-HD tries its core's stream when DTS passes, then PCM opens again and the first error is kept for `AudioOutput`.
- FFmpeg's spdif muxer wraps each packet. A burst is one chunk of the ring at the carrier's rate and channels, so the device's played count stays the clock.
- The ring sends a burst whole even across a seek and pause bursts in every gap. Muted or paused, the device keeps running on pause bursts, so the receiver stays locked.

## iOS

The libraries are frameworks in the app, and PCM plays through the AudioQueue macOS uses. An interruption restarts its timeline from zero, so the played count adds the timelines up. There is no passthrough.

- While the app wants a player playing, from `Play` to a pause, the end, a failure or `Close`, it holds the session with `audio.HoldSession(core.AudioSessionPlayback)`, so the Ring/Silent switch does not silence it. NSGo restores and deactivates the session after the last holder.
- An interruption beginning pauses the player, and its end plays it again when the system says it should resume and the interruption made the pause. An old device becoming unavailable, as headphones unplugged, pauses it.
- In the background a player pauses unless the app's Info.plist lists the `audio` background mode and its source has sound. Then a timer runs the presenter and the picture's packets are dropped; coming back seeks exactly to decode the picture again.
