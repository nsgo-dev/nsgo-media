package ffmpeg

import (
	"bytes"
	"testing"
)

// A colorTagger makes streams that leave their color out say limited-range
// BT.709, and passes on what it cannot read as it is.
func TestColorTagger(t *testing.T) {
	mustLoad(t)
	const w, h = 320, 180
	for _, tc := range []struct {
		encoder, pixFmt, decoder string
		options                  map[string]string
	}{
		{"libopenh264", "yuv420p", "h264", nil},
		{"h264_videotoolbox", "nv12", "h264", map[string]string{"realtime": "1", "allow_sw": "1"}},
		{"h264_nvenc", "nv12", "h264", map[string]string{"tune": "ull", "delay": "0"}},
		{"hevc_videotoolbox", "nv12", "hevc", map[string]string{"realtime": "1", "allow_sw": "1"}},
		{"hevc_nvenc", "nv12", "hevc", map[string]string{"tune": "ull", "delay": "0"}},
		{"av1_nvenc", "nv12", "libdav1d", map[string]string{"tune": "ull", "delay": "0"}},
		{"libaom-av1", "yuv420p", "libdav1d", map[string]string{"usage": "realtime", "lag-in-frames": "0"}},
	} {
		t.Run(tc.encoder, func(t *testing.T) {
			if !HasEncoder(tc.encoder) || !HasDecoder(tc.decoder) {
				t.Skip("not in the libraries")
			}
			enc, err := NewEncoder(EncoderConfig{Name: tc.encoder, PixFmt: tc.pixFmt, Width: w, Height: h, FPS: 60, BitRate: 1_000_000, Options: tc.options})
			if err != nil {
				t.Skip(err)
			}
			defer enc.Close()
			tagger, err := newColorTagger(i32(ptr(enc.ctx), offAVCodecContextCodecId))
			if err != nil {
				t.Fatal(err)
			}
			defer tagger.close()

			units := encodeGradients(t, enc, tc.pixFmt, w, h, 3, 1)
			packet := avPacketAlloc()
			defer packet.Free()
			for i := range 2 { // keyframes
				if got := unitColor(t, tc.decoder, units[i]); got == ColorSpaceBT709 {
					t.Skip("the encoder tags its streams without being told to")
				}
				packet.SetData(units[i])
				packet.SetTimestamps(int64(i), int64(i))
				tagger.tag(packet)
				if packet.PTS() != int64(i) {
					t.Errorf("unit %d came back at %d", i, packet.PTS())
				}
				if got := unitColor(t, tc.decoder, packet.Data()); got != ColorSpaceBT709 {
					t.Errorf("unit %d has matrix %d", i, got)
				}
			}

			garbage := bytes.Repeat([]byte{0, 0, 1, 0x67, 0xff}, 4)
			for range 2 {
				packet.SetData(garbage)
				packet.SetTimestamps(7, 7)
				tagger.tag(packet)
				if !bytes.Equal(packet.Data(), garbage) || packet.PTS() != 7 {
					t.Errorf("a unit it cannot read came back as %x at %d", packet.Data(), packet.PTS())
				}
			}
		})
	}
}

// unitColor is the matrix a new decoder says the keyframe unit has.
func unitColor(t *testing.T, decoder string, unit []byte) int32 {
	t.Helper()
	dec, err := NewRawDecoder(decoder, 1, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	frame, packet := NewFrame(), avPacketAlloc()
	defer frame.Free()
	defer packet.Free()
	packet.SetData(unit)
	if err := dec.Send(packet); err != nil {
		t.Fatal(err)
	}
	dec.Send(nil)
	if err := dec.Receive(frame); err != nil {
		t.Fatal(err)
	}
	return frame.ColorSpace()
}
