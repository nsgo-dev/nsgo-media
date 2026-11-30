package mediafile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

func TestWritesEachAudioFile(t *testing.T) {
	mustLoad(t)
	for _, c := range []struct {
		name, file, container string
		rate, channels        int
		format, codec         string
		// slack is how much longer the decoded audio may be: ADTS keeps
		// no encoder delay, so a decoder gives out AAC's priming.
		slack time.Duration
	}{
		{name: "AAC in M4A", file: "a.m4a", rate: 48000, channels: 2, format: "mov,mp4,m4a", codec: "aac"},
		{name: "mono AAC in M4A at 44.1 kHz", file: "mono.M4A", rate: 44100, channels: 1, format: "mov,mp4,m4a", codec: "aac"},
		{name: "AAC in ADTS", file: "a.aac", rate: 48000, channels: 2, format: "aac", codec: "aac", slack: 50 * time.Millisecond},
		{name: "MP3", file: "a.mp3", rate: 48000, channels: 2, format: "mp3", codec: "mp3"},
		{name: "mono MP3 at 44.1 kHz", file: "mono.mp3", rate: 44100, channels: 1, format: "mp3", codec: "mp3"},
		{name: "MP3 named by Container", file: "a.bin", container: MP3, rate: 48000, channels: 2, format: "mp3", codec: "mp3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), c.file)
			aw, err := CreateAudio(path, AudioConfig{Container: c.container, SampleRate: c.rate, Channels: c.channels})
			if err != nil {
				t.Fatal(err)
			}
			const duration = 1500 * time.Millisecond
			pcm := tone(int(duration.Seconds()*float64(c.rate)), c.rate, c.channels)
			// Samples in uneven pieces, as an app's mixer gives them.
			for len(pcm) > 0 {
				n := min(len(pcm), (777+len(pcm)%500)*c.channels)
				if err := aw.WriteAudio(pcm[:n]); err != nil {
					t.Fatal(err)
				}
				pcm = pcm[n:]
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the path holds a file before Close: %v", err)
			}
			if err := aw.Close(); err != nil {
				t.Fatal(err)
			}
			if err := aw.WriteAudio(tone(10, c.rate, c.channels)); !errors.Is(err, ErrClosed) {
				t.Errorf("WriteAudio after Close: %v", err)
			}
			if left := leftovers(t, filepath.Dir(path)); len(left) != 1 {
				t.Errorf("the directory holds %v", left)
			}

			in, err := ffmpeg.Open(path, nil, new(atomic.Bool))
			if err != nil {
				t.Fatal(err)
			}
			format, streams := in.Format.FormatName(), in.Format.Streams()
			if len(streams) != 1 {
				t.Fatalf("%d streams, want 1", len(streams))
			}
			par := streams[0].Params()
			codec, rate, channels := par.CodecName(), par.SampleRate(), par.Channels()
			in.Close()
			if !strings.HasPrefix(format, c.format) || codec != c.codec || rate != c.rate || channels != c.channels {
				t.Errorf("%s of %s at %d Hz and %d channels; want %s of %s at %d and %d", format, codec, rate, channels, c.format, c.codec, c.rate, c.channels)
			}
			pcm, err = DecodeAudio(path, c.rate, c.channels)
			if err != nil {
				t.Fatal(err)
			}
			d := time.Duration(len(pcm) / c.channels * int(time.Second) / c.rate)
			if d < duration-25*time.Millisecond || d > duration+25*time.Millisecond+c.slack {
				t.Errorf("DecodeAudio gave %v, want %v", d, duration)
			}
			var peak float32
			for _, s := range pcm[len(pcm)/4 : len(pcm)/2] {
				peak = max(peak, s)
			}
			if peak < 0.2 || peak > 0.4 {
				t.Errorf("the decoded tone peaks at %v, want 0.3", peak)
			}
		})
	}
}

func TestAudioAbortLeavesNoFile(t *testing.T) {
	mustLoad(t)
	for _, file := range []string{"a.m4a", "a.aac", "a.mp3"} {
		t.Run(file, func(t *testing.T) {
			dir := t.TempDir()
			aw, err := CreateAudio(filepath.Join(dir, file), AudioConfig{SampleRate: 48000, Channels: 2})
			if err != nil {
				t.Fatal(err)
			}
			if err := aw.WriteAudio(tone(48000, 48000, 2)); err != nil {
				t.Fatal(err)
			}
			if err := aw.Abort(); err != nil {
				t.Fatal(err)
			}
			if left := leftovers(t, dir); len(left) != 0 {
				t.Errorf("Abort left %v", left)
			}
			if err := aw.Close(); !errors.Is(err, ErrClosed) {
				t.Errorf("Close after Abort: %v", err)
			}
		})
	}
}

func TestCreateAudioRefuses(t *testing.T) {
	mustLoad(t)
	dir := t.TempDir()
	for name, c := range map[string]struct {
		file string
		cfg  AudioConfig
	}{
		"an unknown extension":   {"a.wav", AudioConfig{SampleRate: 48000, Channels: 2}},
		"an unknown container":   {"a.mp3", AudioConfig{Container: "ogg", SampleRate: 48000, Channels: 2}},
		"no sample rate":         {"a.m4a", AudioConfig{Channels: 2}},
		"no channels":            {"a.aac", AudioConfig{SampleRate: 48000}},
		"nine channels":          {"a.m4a", AudioConfig{SampleRate: 48000, Channels: 9}},
		"three channels for MP3": {"a.mp3", AudioConfig{SampleRate: 48000, Channels: 3}},
	} {
		if _, err := CreateAudio(filepath.Join(dir, c.file), c.cfg); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if left := leftovers(t, dir); len(left) != 0 {
		t.Errorf("refusals left %v", left)
	}

	// A part frame is refused without failing the file.
	aw, err := CreateAudio(filepath.Join(dir, "a.mp3"), AudioConfig{SampleRate: 48000, Channels: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := aw.WriteAudio(make([]float32, 3)); err == nil {
		t.Error("samples of a part frame were taken")
	}
	if err := aw.WriteAudio(tone(4800, 48000, 2)); err != nil {
		t.Fatal(err)
	}
	if err := aw.Close(); err != nil {
		t.Fatal(err)
	}
	if left := leftovers(t, dir); len(left) != 1 {
		t.Errorf("the directory holds %v", left)
	}
}
