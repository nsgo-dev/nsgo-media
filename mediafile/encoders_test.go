package mediafile

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// TestEncoders checks that Encoders lists, in CreateVideo's order and once each, exactly the platform's encoders of each codec that CreateVideo opens when asked for them by name, and that later calls return the same list.
func TestEncoders(t *testing.T) {
	mustLoad(t)
	if _, err := Encoders("av1"); err == nil {
		t.Error("Encoders(av1) gave no error")
	}
	for _, codec := range []string{H264, HEVC, ProRes, ProRes4444, VP9} {
		t.Run(codec, func(t *testing.T) {
			got, err := Encoders(codec)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%+v", got)
			var names []string
			for _, s := range videoEncoders(codec, false) {
				if !slices.Contains(names, s.name) {
					names = append(names, s.name)
				}
			}
			// The listed names are a subsequence of the platform's.
			i := 0
			for _, e := range got {
				for i < len(names) && names[i] != e.Name {
					i++
				}
				if i == len(names) {
					t.Fatalf("%s is listed out of order or is not one of %v", e.Name, names)
				}
				i++
				if !slices.ContainsFunc(videoEncoders(codec, false), func(s videoSpec) bool { return s.name == e.Name && s.hardware == e.Hardware }) {
					t.Errorf("%+v has no such spec", e)
				}
			}
			for _, name := range names {
				at := slices.IndexFunc(got, func(e EncoderInfo) bool { return e.Name == name })
				container := "a.mov"
				if codec == VP9 {
					container = "a.webm"
				}
				vw, err := CreateVideo(filepath.Join(t.TempDir(), container), VideoConfig{Video: VideoStream{Codec: codec, Encoder: name, Width: 256, Height: 256, RateNum: 30}})
				if (at >= 0) != (err == nil) {
					t.Errorf("%s listed %v, but CreateVideo with it gave %v", name, at >= 0, err)
				}
				if err != nil && !errors.Is(err, ErrNoEncoder) {
					t.Errorf("%s did not open with %v, which is not ErrNoEncoder", name, err)
				}
				if err == nil {
					// The listed kind is the one CreateVideo opened: hardware when its hardware attempt did.
					if at >= 0 && vw.video.spec.hardware != got[at].Hardware {
						t.Errorf("%s listed with Hardware %v, but CreateVideo opened it with Hardware %v", name, got[at].Hardware, vw.video.spec.hardware)
					}
					vw.Abort()
				}
			}
			again, err := Encoders(codec)
			if err != nil || !slices.Equal(again, got) {
				t.Errorf("a second call gave %+v, %v, want %+v", again, err, got)
			}
			if len(again) > 0 {
				again[0].Name = "changed"
				if third, _ := Encoders(codec); third[0].Name == "changed" {
					t.Error("changing a returned list changed the cached one")
				}
			}
		})
	}
}

// TestEncodersWithoutVAAPI runs the test binary again with libva pointed at a driver that does not exist, as on a Linux machine without VAAPI, where HEVC has no encoder and H.264 only OpenH264.
func TestEncodersWithoutVAAPI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("VAAPI is Linux's")
	}
	if os.Getenv("NSGO_MEDIA_TEST_NO_VAAPI") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestEncodersWithoutVAAPI$", "-test.v")
		cmd.Env = append(os.Environ(), "NSGO_MEDIA_TEST_NO_VAAPI=1", "LIBVA_DRIVER_NAME=nsgo-media-no-such-driver")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "--- PASS: TestEncodersWithoutVAAPI") {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	mustLoad(t)
	hevc, err := Encoders(HEVC)
	if err != nil {
		t.Fatal(err)
	}
	if len(hevc) != 0 {
		t.Errorf("Encoders(hevc) = %+v, want none", hevc)
	}
	h264, err := Encoders(H264)
	if err != nil {
		t.Fatal(err)
	}
	if want := []EncoderInfo{{Name: "libopenh264"}}; !slices.Equal(h264, want) {
		t.Errorf("Encoders(h264) = %+v, want %+v", h264, want)
	}
}

// TestErrNoEncoder checks that only an encoder that does not open gives ErrNoEncoder.
func TestErrNoEncoder(t *testing.T) {
	dir := t.TempDir()
	_, err := CreateVideo(filepath.Join(dir, "a.mp4"), VideoConfig{Video: VideoStream{Codec: H264, Encoder: "no_such_encoder", Width: 256, Height: 256, RateNum: 30}})
	if !errors.Is(err, ErrNoEncoder) {
		t.Errorf("an encoder this platform does not have gave %v, want ErrNoEncoder", err)
	}
	_, err = CreateVideo(filepath.Join(dir, "b.mp4"), VideoConfig{Video: VideoStream{Codec: H264, Width: 255, Height: 256, RateNum: 30}})
	if err == nil || errors.Is(err, ErrNoEncoder) {
		t.Errorf("an odd width gave %v, want an error other than ErrNoEncoder", err)
	}
	_, err = CreateVideo(filepath.Join(t.TempDir(), "missing", "c.mp4"), VideoConfig{Video: VideoStream{Codec: H264, Width: 256, Height: 256, RateNum: 30}})
	if err == nil || errors.Is(err, ErrNoEncoder) {
		t.Errorf("a folder that does not exist gave %v, want an error other than ErrNoEncoder", err)
	}
}
