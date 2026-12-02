package mediafile

import (
	"errors"
	"fmt"
	"image"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// ErrClosed is what a VideoWriter's or AudioWriter's methods return after Close or Abort.
var ErrClosed = errors.New("mediafile: the writer is closed")

// ErrNoEncoder is wrapped by the error CreateVideo and CreateAudio return when none of the codec's encoders opened on this machine: none is in the FFmpeg libraries, none takes the stream's settings, or the one VideoStream.Encoder names is not among them. The message still says why each failed. A caller falls back to another codec on errors.Is(err, ErrNoEncoder) and treats every other error as the file's.
var ErrNoEncoder = errors.New("mediafile: no encoder opened")

// VideoWriter writes a video file. Its frames and samples go in through WriteVideo or WriteFrame and WriteAudio, which are safe to call from more than one goroutine but are ordered as they are called. The file is written beside its path under a temporary name, and Close moves it to the path when it is finished; Abort removes it, so no unfinished file is left at the path.
type VideoWriter struct {
	mu        sync.Mutex
	path, tmp string
	mux       *ffmpeg.Muxer
	video     *videoTrack
	audio     *audioTrack
	err       error // the first error, after which nothing is written
	closed    bool
	size      atomic.Int64 // what Size reports, kept after each write so Size never waits for one
}

// CreateVideo starts writing the video file cfg describes at path.
func CreateVideo(path string, cfg VideoConfig) (*VideoWriter, error) {
	container, err := containerOf(path, cfg.Container)
	if err != nil {
		return nil, err
	}
	v := cfg.Video
	if v.Codec == "" {
		v.Codec = H264
		if container == WebM {
			v.Codec = VP9
		}
	}
	if err := checkVideo(container, v); err != nil {
		return nil, err
	}
	if a := cfg.Audio; a != nil && (a.SampleRate <= 0 || a.Channels < 1 || a.Channels > 8) {
		return nil, fmt.Errorf("mediafile: audio of %d Hz and %d channels; give a rate and 1 to 8 channels", a.SampleRate, a.Channels)
	}
	if err := ffmpeg.Load(); err != nil {
		return nil, err
	}
	abs, tmp, err := createTemp(path)
	if err != nil {
		return nil, err
	}
	w := &VideoWriter{path: abs, tmp: tmp}
	fail := func(err error) (*VideoWriter, error) {
		w.release()
		os.Remove(tmp)
		return nil, err
	}
	if w.mux, err = ffmpeg.NewMuxer("file:"+tmp, container); err != nil {
		return fail(err)
	}
	if w.video, err = newVideoTrack(w.mux, v); err != nil {
		return fail(err)
	}
	if cfg.Audio != nil {
		if w.audio, err = newAudioTrack(w.mux, container, *cfg.Audio); err != nil {
			return fail(err)
		}
	}
	var opts map[string]string
	if container == MP4 {
		// The index goes before the media, so players start before the
		// whole file is read.
		opts = map[string]string{"movflags": "+faststart"}
	}
	if err := w.mux.Start(opts); err != nil {
		return fail(err)
	}
	w.size.Store(w.mux.Pos())
	return w, nil
}

// createTemp makes the empty file a writer writes beside path, hidden
// under a temporary name, and returns path made absolute and the file's.
func createTemp(path string) (abs, tmp string, err error) {
	if abs, err = filepath.Abs(path); err != nil {
		return "", "", err
	}
	f, err := os.CreateTemp(filepath.Dir(abs), "."+filepath.Base(abs)+".*.part")
	if err != nil {
		return "", "", err
	}
	f.Close()
	return abs, f.Name(), nil
}

// moveDone moves the finished file tmp to path when err is nil, and
// otherwise, or when it cannot, removes it.
func moveDone(tmp, path string, err error) error {
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

func containerOf(path, container string) (string, error) {
	if container != "" {
		switch c := strings.ToLower(container); c {
		case MP4, MOV, WebM:
			return c, nil
		}
		return "", fmt.Errorf("mediafile: unknown container %q; use mp4, mov or webm", container)
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".m4v":
		return MP4, nil
	case ".mov":
		return MOV, nil
	case ".webm":
		return WebM, nil
	}
	return "", fmt.Errorf("mediafile: no container for %q; name it .mp4, .m4v, .mov or .webm, or set Container", filepath.Base(path))
}

// containerCodecs are the video codecs each container takes.
var containerCodecs = map[string][]string{
	MP4:  {H264, HEVC},
	MOV:  {H264, HEVC, ProRes, ProRes4444},
	WebM: {VP9},
}

func checkVideo(container string, v VideoStream) error {
	if !slices.Contains(containerCodecs[container], v.Codec) {
		return fmt.Errorf("mediafile: %s does not take %q video; it takes %s", container, v.Codec, strings.Join(containerCodecs[container], ", "))
	}
	if v.Alpha && v.Codec != ProRes4444 && v.Codec != VP9 {
		return fmt.Errorf("mediafile: %s keeps no alpha; use prores4444 or vp9", v.Codec)
	}
	if v.Width <= 0 || v.Height <= 0 || v.Width%2 != 0 || v.Height%2 != 0 {
		return fmt.Errorf("mediafile: size %dx%d must be positive and even", v.Width, v.Height)
	}
	if v.RateNum <= 0 || v.RateDen < 0 || v.RateNum > math.MaxInt32 || v.RateDen > math.MaxInt32 {
		return fmt.Errorf("mediafile: frame rate %d/%d must be positive", v.RateNum, v.RateDen)
	}
	if v.Quality < 0 || v.Quality > 100 || v.Bitrate < 0 {
		return fmt.Errorf("mediafile: quality %d must be 1 to 100, and bit rate %d not negative", v.Quality, v.Bitrate)
	}
	return nil
}

// Encoder is the FFmpeg encoder writing the video, such as
// "h264_videotoolbox".
func (w *VideoWriter) Encoder() string { return w.video.spec.name }

// Hardware reports the video encoder running on hardware.
func (w *VideoWriter) Hardware() bool { return w.video.spec.hardware }

// WriteVideo encodes the next frame, which is the stream's size:
// *image.RGBA is premultiplied and *image.NRGBA straight alpha, as Go's
// image package has them; any other image is drawn into an RGBA first.
// Without Alpha, the frame shows as if over black.
//
// The frame shows one frame at the stream's rate after the last, so frames written with WriteVideo alone keep a constant rate.
func (w *VideoWriter) WriteVideo(img image.Image) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.usable(); err != nil {
		return err
	}
	w.err = w.video.write(w.mux, img, w.video.next())
	w.size.Store(w.mux.Pos())
	return w.err
}

// WriteVideoAt encodes img as WriteVideo does, showing at t from the file's start, so frames come at a variable rate, as a screen recorder writes a frame only when the screen changes. Each frame lasts until the next, and the last one frame at the stream's rate, which also sets the encoder's rate control and keyframe interval.
//
// t rounds to the video's timestamp unit, which is no finer than 1/90000 s and divides a frame at the stream's rate (1/90000 s at 24, 25, 30 or 30000/1001 frames a second); WebM keeps milliseconds. A t before 0, or not after the last frame's once rounded, returns an error and writes nothing, and the writer goes on.
func (w *VideoWriter) WriteVideoAt(img image.Image, t time.Duration) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.usable(); err != nil {
		return err
	}
	pts, err := w.video.at(t)
	if err != nil {
		return err
	}
	w.err = w.video.write(w.mux, img, pts)
	w.size.Store(w.mux.Pos())
	return w.err
}

// WriteFrame encodes the next frame from f's pixels in place, one frame at the stream's rate after the last as WriteVideo does, with no conversion in Go: swscale reads its rows at their stride straight into the encoder's pixel format. A track with Alpha unpremultiplies BGRA and RGBA in Go first, as WriteVideo does an *image.RGBA; without Alpha they show as if over black. WriteFrame keeps nothing of f once it returns. A frame of another size or a buffer too small for it fails the file, as WriteVideo's does.
func (w *VideoWriter) WriteFrame(f Frame) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.usable(); err != nil {
		return err
	}
	w.err = w.video.writeFrame(w.mux, f, w.video.next())
	w.size.Store(w.mux.Pos())
	return w.err
}

// WriteAudio encodes samples, interleaved by channel, as the next of the
// audio track's; each call may hold any number of them. It fails when the
// file has no audio track.
func (w *VideoWriter) WriteAudio(samples []float32) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.usable(); err != nil {
		return err
	}
	if w.audio == nil {
		return errors.New("mediafile: the file has no audio track")
	}
	if len(samples)%w.audio.channels != 0 {
		return fmt.Errorf("mediafile: %d samples are not whole frames of %d channels", len(samples), w.audio.channels)
	}
	w.err = w.audio.write(w.mux, samples, false)
	w.size.Store(w.mux.Pos())
	return w.err
}

// Size is the number of bytes written to the file so far. It grows as the muxer writes, which in WebM is a cluster at a time, from one keyframe to the next, and after a successful Close it is the finished file's size. It never waits for a write in progress, and is safe to call from any goroutine.
func (w *VideoWriter) Size() int64 { return w.size.Load() }

func (w *VideoWriter) usable() error {
	if w.closed {
		return ErrClosed
	}
	return w.err
}

// Close drains the encoders, writes the file's trailer and moves the file
// to its path. When it or an earlier write failed, it removes the file and
// returns that error.
func (w *VideoWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return ErrClosed
	}
	err := w.err
	if err == nil {
		err = w.drain()
	}
	return w.finish(err)
}

// ClosePartial finishes the file as Close does, but after a write failed it keeps the frames written before the failure, as a screen recorder keeps a take when the GPU resets partway through it: it drains what the encoders still give, ignoring their errors, writes the trailer and moves the file to its path. It returns nil when the file is at its path, and removes the file and returns the error when no video packet reached it or the trailer cannot be written, as when the disk is full. The write's error is not returned again; the caller has had it from the write. With no failed write, ClosePartial is Close.
func (w *VideoWriter) ClosePartial() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return ErrClosed
	}
	if w.err == nil {
		return w.finish(w.drain())
	}
	// The encoder that failed may give nothing more, or fail again; the packets already muxed stand either way.
	w.drain()
	if w.mux.Packets(w.video.stream) == 0 {
		return w.finish(fmt.Errorf("mediafile: no video was written before the write failed: %w", w.err))
	}
	return w.finish(nil)
}

// drain encodes what the encoders still hold and muxes it.
func (w *VideoWriter) drain() error {
	if err := w.video.flush(w.mux); err != nil {
		return err
	}
	if w.audio != nil {
		return w.audio.write(w.mux, nil, true)
	}
	return nil
}

// finish writes the trailer when err is nil, frees the tracks and moves the file to its path, or removes it when err or finishing fails, returning that error.
func (w *VideoWriter) finish(err error) error {
	if err == nil {
		err = w.mux.Finish()
	}
	if cerr := w.release(); err == nil {
		err = cerr
	}
	if err == nil {
		// The trailer may rewrite the file, as MP4's faststart does, so its size is read from the file itself.
		var fi os.FileInfo
		if fi, err = os.Stat(w.tmp); err == nil {
			w.size.Store(fi.Size())
		}
	}
	return moveDone(w.tmp, w.path, err)
}

// Abort stops writing without finishing the file and removes it.
func (w *VideoWriter) Abort() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return ErrClosed
	}
	w.release()
	return os.Remove(w.tmp)
}

// release frees the tracks and closes the muxer's file.
func (w *VideoWriter) release() error {
	w.closed = true
	if w.video != nil {
		w.video.close()
	}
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
