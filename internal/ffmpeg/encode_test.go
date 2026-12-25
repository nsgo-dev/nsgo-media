package ffmpeg

import (
	"errors"
	"testing"
	"unsafe"
)

// TestEncodeDecode encodes moving gradients in 4:2:0 for latency with each
// encoder the libraries carry: every frame gives its packet at once and in
// order, a keyframe comes when asked for, and each decoder, in software and
// on NVIDIA's hardware, gives the same pictures back. An encoder the
// libraries lack, as releases before ffmpeg-9.1-2 lack all but h264's, or
// the machine cannot open is skipped.
func TestEncodeDecode(t *testing.T) {
	mustLoad(t)
	type decoder struct{ name, device string }
	nvenc := map[string]string{"preset": "p1", "tune": "ull", "zerolatency": "1", "delay": "0", "forced-idr": "1"}
	for _, tc := range []struct {
		name, encoder, pixFmt string
		options               map[string]string
		decoders              []decoder
	}{
		{"VP8", "libvpx", "yuv420p", map[string]string{"deadline": "realtime", "cpu-used": "8", "lag-in-frames": "0"}, []decoder{{"vp8", ""}, {"vp8", "cuda"}}},
		{"AV1", "libaom-av1", "yuv420p", map[string]string{"usage": "realtime", "aom-params": "cpu-used=9", "row-mt": "1", "lag-in-frames": "0"}, []decoder{{"libdav1d", ""}, {"av1", "cuda"}}},
		{"H.264 Media Foundation", "h264_mf", "nv12", map[string]string{"rate_control": "cbr", "hw_encoding": "0"}, []decoder{{"h264", ""}}},
		{"H.264 NVENC", "h264_nvenc", "nv12", nvenc, []decoder{{"h264", ""}, {"h264", "cuda"}}},
		{"HEVC NVENC", "hevc_nvenc", "nv12", nvenc, []decoder{{"hevc", ""}, {"hevc", "cuda"}}},
		{"AV1 NVENC", "av1_nvenc", "nv12", nvenc, []decoder{{"libdav1d", ""}, {"av1", "cuda"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !HasEncoder(tc.encoder) {
				t.Skipf("the libraries have no %s", tc.encoder)
			}
			const w, h, frames, key = 640, 360, 60, 30
			enc, err := NewEncoder(EncoderConfig{Name: tc.encoder, PixFmt: tc.pixFmt, Width: w, Height: h, FPS: 60, BitRate: 6_000_000, GOPSize: 1 << 20, Threads: 4, Options: tc.options})
			if err != nil {
				t.Skip(err)
			}
			defer enc.Close()
			packets := encodeGradients(t, enc, tc.pixFmt, w, h, frames, key)
			for _, d := range tc.decoders {
				name := d.name
				if d.device != "" {
					name += " " + d.device
				}
				t.Run(name, func(t *testing.T) {
					if !HasDecoder(d.name) || d.device != "" && !DecoderSupportsHW(d.name, d.device) {
						t.Skipf("no %s decoding here", name)
					}
					dec, err := NewRawDecoder(d.name, 1, d.device, 0)
					if err != nil {
						t.Fatal(err)
					}
					defer dec.Close()
					checkGradients(t, dec, d.device != "", packets, w, h)
				})
			}
		})
	}
}

// gradientLuma is the luma of frame n's picture at x, y, within limited range.
func gradientLuma(n, x, y int) byte { return byte(40 + (x/4+y/3+2*n)%160) }

// encodeGradients encodes frames of gradientLuma with grey chroma, asking
// for a keyframe at key, and returns a packet for each.
func encodeGradients(t *testing.T, enc *Encoder, pixFmt string, w, h, frames, key int) [][]byte {
	t.Helper()
	frame, packet := NewFrame(), avPacketAlloc()
	defer frame.Free()
	defer packet.Free()
	if err := frame.AllocBuffer(w, h, PixelFormat(pixFmt)); err != nil {
		t.Fatal(err)
	}
	var packets [][]byte
	for n := range frames {
		if err := frame.MakeWritable(); err != nil {
			t.Fatal(err)
		}
		luma, stride := frame.Plane(0)
		for y := range h {
			row := unsafe.Slice((*byte)(unsafe.Add(luma, y*stride)), w)
			for x := range row {
				row[x] = gradientLuma(n, x, y)
			}
		}
		for i := 1; i < 3; i++ {
			chroma, stride := frame.Plane(i)
			if chroma == nil {
				break // nv12's second plane holds both
			}
			plane := unsafe.Slice((*byte)(chroma), stride*h/2)
			for j := range plane {
				plane[j] = 128
			}
		}
		frame.SetPTS(int64(n))
		frame.SetPictType(PictTypeNone)
		if n == key {
			frame.SetPictType(PictTypeI)
		}
		if err := enc.Send(frame); err != nil {
			t.Fatalf("frame %d: %v", n, err)
		}
		if err := enc.Receive(packet); err != nil {
			t.Fatalf("frame %d gives no packet: %v", n, err)
		}
		if packet.PTS() != int64(n) || packet.Key() != (n == 0 || n == key) {
			t.Fatalf("frame %d gives the packet of %d, key %v", n, packet.PTS(), packet.Key())
		}
		packets = append(packets, append([]byte(nil), packet.Data()...))
		packet.Unref()
	}
	return packets
}

// checkGradients decodes packets and compares each picture's luma with the
// frame's encodeGradients drew.
func checkGradients(t *testing.T, dec *Decoder, hardware bool, packets [][]byte, w, h int) {
	t.Helper()
	frame, memory, packet := NewFrame(), NewFrame(), avPacketAlloc()
	defer frame.Free()
	defer memory.Free()
	defer packet.Free()
	pictures := 0
	var worst float64
	receive := func() {
		for {
			err := dec.Receive(frame)
			if errors.Is(err, ErrAgain) || errors.Is(err, ErrEOF) {
				return
			}
			if err != nil {
				t.Fatalf("picture %d: %v", pictures, err)
			}
			if frame.Hardware() != hardware || frame.Width() != w || frame.Height() != h {
				t.Fatalf("picture %d is %d×%d, hardware %v", pictures, frame.Width(), frame.Height(), frame.Hardware())
			}
			picture := frame
			if hardware {
				if err := frame.TransferTo(memory); err != nil {
					t.Fatal(err)
				}
				picture = memory
			}
			luma, stride := picture.Plane(0)
			sum := 0
			for y := range h {
				for x, v := range unsafe.Slice((*byte)(unsafe.Add(luma, y*stride)), w) {
					sum += max(int(v), int(gradientLuma(pictures, x, y))) - min(int(v), int(gradientLuma(pictures, x, y)))
				}
			}
			worst = max(worst, float64(sum)/float64(w*h))
			pictures++
			frame.Unref()
		}
	}
	for i, data := range packets {
		if err := packet.SetData(data); err != nil {
			t.Fatal(err)
		}
		packet.SetTimestamps(int64(i), int64(i))
		if err := dec.Send(packet); err != nil {
			t.Fatalf("packet %d: %v", i, err)
		}
		packet.Unref()
		receive()
	}
	if err := dec.Send(nil); err != nil {
		t.Fatal(err)
	}
	receive()
	if pictures != len(packets) {
		t.Errorf("%d pictures of %d packets", pictures, len(packets))
	}
	if worst > 6 {
		t.Errorf("a picture's luma is %.2f off on average", worst)
	}
	t.Logf("%d pictures, luma at most %.2f off on average", pictures, worst)
}
