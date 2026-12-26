package mediafile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// DecodeAudio decodes the first audio track of the file at path into
// float32 samples interleaved by channel, at rate with channels in
// FFmpeg's default layout for that count, resampling and remixing as
// needed.
func DecodeAudio(path string, rate, channels int) ([]float32, error) {
	if rate <= 0 || channels < 1 || channels > 8 {
		return nil, fmt.Errorf("mediafile: decode to %d Hz and %d channels; give a rate and 1 to 8 channels", rate, channels)
	}
	in, err := ffmpeg.Open(path, nil, new(atomic.Bool))
	if err != nil {
		return nil, err
	}
	defer in.Close()
	var st *ffmpeg.Stream
	for _, s := range in.Format.Streams() {
		if s.Params().Type() == ffmpeg.MediaAudio {
			st = s
			break
		}
	}
	if st == nil {
		return nil, errors.New("mediafile: the file has no audio track")
	}
	dec, err := ffmpeg.NewDecoder(st.Params(), st.TimeBase(), 0, "", 0)
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	res := ffmpeg.NewResampler(rate, channels)
	defer res.Close()
	pkt, frame := ffmpeg.NewPacket(), ffmpeg.NewFrame()
	if pkt == nil || frame == nil {
		return nil, errors.New("mediafile: out of memory")
	}
	defer pkt.Free()
	defer frame.Free()
	var out []float32
	dur := st.Duration()
	if dur <= 0 {
		dur = in.Format.Duration()
	}
	if dur > 0 {
		est := int(dur.Seconds()*float64(rate))*channels + rate*channels/10
		if est > 0 && est <= 64<<20 {
			out = make([]float32, 0, est)
		}
	}
	receive := func() error {
		for {
			err := dec.Receive(frame)
			if ffmpeg.IsAgain(err) || ffmpeg.IsEOF(err) {
				return nil
			}
			if err != nil {
				return err
			}
			samples, err := res.Convert(frame)
			frame.Unref()
			if err != nil {
				return err
			}
			out = append(out, samples...)
		}
	}
	for {
		err := in.Format.ReadPacket(pkt)
		if ffmpeg.IsEOF(err) {
			break
		}
		if err != nil {
			return nil, err
		}
		if pkt.StreamIndex() != st.Index() {
			pkt.Unref()
			continue
		}
		for {
			err = dec.Send(pkt)
			if !ffmpeg.IsAgain(err) {
				break
			}
			// The decoder gives out frames before it takes more.
			if err := receive(); err != nil {
				return nil, err
			}
		}
		pkt.Unref()
		// A damaged packet is skipped, as a player skips it.
		if err != nil && !errors.Is(err, ffmpeg.ErrInvalidData) {
			return nil, err
		}
		if err := receive(); err != nil {
			return nil, err
		}
	}
	if err := dec.Send(nil); err != nil && !ffmpeg.IsEOF(err) {
		return nil, err
	}
	if err := receive(); err != nil {
		return nil, err
	}
	rest, err := res.Flush()
	if err != nil {
		return nil, err
	}
	return append(out, rest...), nil
}

// AudioWriter writes an audio file. Its samples go in through WriteAudio,
// which is safe to call from more than one goroutine but is ordered as it
// is called. Like a VideoWriter's, its file appears at its path only when
// Close finishes it.
type AudioWriter struct {
	mu        sync.Mutex
	path, tmp string
	mux       *ffmpeg.Muxer
	audio     *audioTrack
	err       error // the first error, after which nothing is written
	closed    bool
}

// audioMuxers are the FFmpeg muxers of CreateAudio's containers; ipod is MP4
// branded as M4A.
var audioMuxers = map[string]string{M4A: "ipod", ADTS: "adts", MP3: "mp3"}

// CreateAudio starts writing the audio file cfg describes at path.
func CreateAudio(path string, cfg AudioConfig) (*AudioWriter, error) {
	container, err := audioContainerOf(path, cfg.Container)
	if err != nil {
		return nil, err
	}
	maxChannels := 8
	if container == MP3 {
		maxChannels = 2
	}
	if cfg.SampleRate <= 0 || cfg.Channels < 1 || cfg.Channels > maxChannels {
		return nil, fmt.Errorf("mediafile: %s of %d Hz and %d channels; give a rate and 1 to %d channels", container, cfg.SampleRate, cfg.Channels, maxChannels)
	}
	if err := ffmpeg.Load(); err != nil {
		return nil, err
	}
	abs, tmp, err := createTemp(path)
	if err != nil {
		return nil, err
	}
	w := &AudioWriter{path: abs, tmp: tmp}
	fail := func(err error) (*AudioWriter, error) {
		w.release()
		os.Remove(tmp)
		return nil, err
	}
	if w.mux, err = ffmpeg.NewMuxer("file:"+tmp, audioMuxers[container]); err != nil {
		return fail(err)
	}
	stream := AudioStream{SampleRate: cfg.SampleRate, Channels: cfg.Channels, Bitrate: cfg.Bitrate}
	if w.audio, err = newAudioTrack(w.mux, container, stream); err != nil {
		return fail(err)
	}
	var opts map[string]string
	if container == M4A {
		opts = map[string]string{"movflags": "+faststart"}
	}
	if err := w.mux.Start(opts); err != nil {
		return fail(err)
	}
	return w, nil
}

func audioContainerOf(path, container string) (string, error) {
	if container != "" {
		switch c := strings.ToLower(container); c {
		case M4A, ADTS, MP3:
			return c, nil
		}
		return "", fmt.Errorf("mediafile: unknown audio container %q; use m4a, adts or mp3", container)
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".m4a":
		return M4A, nil
	case ".aac":
		return ADTS, nil
	case ".mp3":
		return MP3, nil
	}
	return "", fmt.Errorf("mediafile: no audio container for %q; name it .m4a, .aac or .mp3, or set Container", filepath.Base(path))
}

// WriteAudio encodes samples, interleaved by channel, as the next of the
// file's; each call may hold any number of them.
func (w *AudioWriter) WriteAudio(samples []float32) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return ErrClosed
	}
	if w.err != nil {
		return w.err
	}
	if len(samples)%w.audio.channels != 0 {
		return fmt.Errorf("mediafile: %d samples are not whole frames of %d channels", len(samples), w.audio.channels)
	}
	w.err = w.audio.write(w.mux, samples, false)
	return w.err
}

// Close drains the encoder, writes the file's trailer and moves the file
// to its path. When it or an earlier write failed, it removes the file and
// returns that error.
func (w *AudioWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return ErrClosed
	}
	err := w.err
	if err == nil {
		err = w.audio.write(w.mux, nil, true)
	}
	if err == nil {
		err = w.mux.Finish()
	}
	if cerr := w.release(); err == nil {
		err = cerr
	}
	return moveDone(w.tmp, w.path, err)
}

// Abort stops writing without finishing the file and removes it.
func (w *AudioWriter) Abort() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return ErrClosed
	}
	w.release()
	return os.Remove(w.tmp)
}

// release frees the track and closes the muxer's file.
func (w *AudioWriter) release() error {
	w.closed = true
	if w.audio != nil {
		w.audio.close()
	}
	var err error
	if w.mux != nil {
		err = w.mux.Close()
		w.mux = nil
	}
	return err
}
