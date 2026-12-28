// Package pipeline plays a media source: a demuxer fills bounded packet
// queues, decoders on their own goroutines turn them into RGBA frames and
// device audio, and a presenter the engine calls picks the frame the clock
// has reached. Audio's played position is the clock; without audio a
// monotonic clock stands in. Seeks raise a generation that drops whatever
// an older one left in flight.
package pipeline

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/audioout"
	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
	"github.com/nsgo-dev/nsgo-media/internal/gpuframe"
)

// Bounds of what one pipeline holds.
const (
	maxQueueBytes   = 48 << 20 // packets of every stream together
	minQueuePackets = 25       // a stream's queue is full past this many packets
	minQueueTime    = 2 * time.Second
	queuedFrames    = 3 // decoded frames waiting for display
	poolFrames      = queuedFrames + 4
	resumeTime      = time.Second
	// absentTime is how far one track is read past another of the same
	// input before the other counts as having nothing there. Files keep
	// their tracks closer together.
	absentTime = 5 * time.Second
	// breakTime is a gap in every track too long to be one: the source's
	// timestamps jump, as where a live stream starts over.
	breakTime = 10 * time.Second
	// extraSurfaces are the surfaces a hardware decoder's pool keeps
	// beyond what decoding needs: 4 for FFmpeg, and where pictures go to
	// the GPU, one for each frame of the pool holding one.
	extraSurfaces = 4 + gpuframe.Supported*poolFrames
)

// EventKind tells events apart.
type EventKind int

const (
	// EventBuffering is the pipeline starting (On) or stopping waiting
	// for data while playing.
	EventBuffering EventKind = iota
	// EventEnded is playback reaching the end without looping.
	EventEnded
	// EventError is a failure that stopped playback, in Err.
	EventError
	// EventHardware is video decoding moving to or off a hardware device
	// (Device, empty for software).
	EventHardware
)

// Event is what the pipeline tells as it plays, from its workers.
type Event struct {
	Kind   EventKind
	On     bool
	Err    error
	Device string
}

// Options configure a pipeline.
type Options struct {
	// Software turns hardware video decoding off.
	Software bool
	// OpenOutput opens the audio device; nil opens the system's default.
	OpenOutput func(audioout.Fill) (audioout.Output, error)
	// Passthrough is the codecs passed undecoded to a receiver, until
	// SetPassthrough changes them.
	Passthrough Passthrough
	// OpenPassthrough opens the device for an IEC 61937 stream; nil opens
	// the system's default.
	OpenPassthrough func(audioout.IEC, audioout.FillIEC) (audioout.Output, error)
	// OnEvent receives events on the pipeline's goroutines; it must not
	// block.
	OnEvent func(Event)
	// failHardware, for tests, fails the hardware decoder's picture at a
	// media time. Where no device opens, a software decoder poses as one.
	failHardware func(pts time.Duration) error
}

// Pipeline is one opened source.
type Pipeline struct {
	opts    Options
	closing atomic.Bool
	ctx     context.Context
	cancel  context.CancelFunc
	openMu  sync.Mutex
	wg      sync.WaitGroup

	in       *ffmpeg.Input   // the main input's
	inputs   []*input        // the main source, then an external audio one
	adaptive *adaptiveStream // an HLS or DASH main source's resources
	info     *Info
	start    time.Duration // the first timestamp, which positions count from

	vq, aq      *packetQueue
	pkts        packetPool
	pool        *framePool
	frames      frameQueue
	cues        cueStore
	subs        map[int]*ffmpeg.Decoder // the demuxer's subtitle decoders
	subTrack    atomic.Int64            // the chosen subtitle track, whose bitmaps decode
	ring        *audioRing
	dev         atomic.Pointer[device]
	pass        atomic.Int64 // Passthrough
	passMask    atomic.Int64 // audioPass once the track's first packet decided it
	opened      atomic.Bool  // Open returned the source
	vp          atomic.Pointer[videoParams]
	hwDevice    atomic.Value // string
	gpuKind     atomic.Int32 // the GPUKind pictures go to the views as
	reopenVideo atomic.Bool
	fellBack    atomic.Uint64 // the generation a hardware decoder failed in, for Tick
	audioOnly   atomic.Bool   // the picture is not decoded (SetAudioOnly)

	genA atomic.Uint64 // gen, for workers to read without the lock
	rate atomic.Uint64 // float64 bits

	// The audio device: the PCM format it opened with, whether a PCM
	// device is paused, and what it plays.
	outMu                sync.Mutex
	outPaused            bool
	outInfo              Output
	pcmRate, pcmChannels int

	mu          sync.Mutex
	cond        *sync.Cond // the demuxer waits on it
	gen         uint64
	videoStream int  // -1 for none
	audioStream int  // -1 for none
	auto        bool // the variant follows the bandwidth
	paused      bool
	loop        bool
	outW, outH  int
	externalID  int

	// The presenter's state, on the engine's goroutine.
	shown, retired *Frame
	waitFirst      bool
	target         time.Duration
	exact          bool
	vdrop          time.Duration // the video a seek to target drops before
	running        bool
	buffering      bool
	ended          bool
	wall           wallClock
	lastPos        time.Duration
	smooth         smoothClock
	silentGen      uint64 // the generation whose sound read so far is over
	halfFrame      time.Duration
	dropped, empty int
	lead           time.Duration // how early a frame shows
	reopenAudio    atomic.Bool
	adaptAt        time.Time // when the variant was last weighed, and changed
	switchedAt     time.Time

	// Stepping, on the engine's goroutine.
	hist        *frameHistory
	steps       int  // frames to step, backward when negative
	detached    bool // the decoders do not go on from the shown frame
	filling     uint64
	fillID      uint64 // the last fill, and what it was for
	fillFor     time.Duration
	fillSpan    time.Duration
	fillAtStart bool
	stepScaler  ffmpeg.Scaler
}

// seekRequest is a seek for the demuxers and, in its flush marker, what
// the decoders drop: audio before target when exact, video before vdrop
// (none when negative), or with back all but a history fill.
type seekRequest struct {
	target time.Duration
	exact  bool
	vdrop  time.Duration
	back   *backFill
	gen    uint64
}

// videoParams are what decoding and converting the playing video track
// need of it; they change with the variant.
type videoParams struct {
	tb  ffmpeg.Rational
	rot int
	sar float64
}

// New makes a pipeline; Open opens its source.
func New(opts Options) *Pipeline {
	// Generation 1 is the first; 0 marks no generation.
	p := &Pipeline{opts: opts, videoStream: -1, audioStream: -1, paused: true, gen: 1, hist: newFrameHistory()}
	p.genA.Store(1)
	p.subTrack.Store(-1)
	p.cond = sync.NewCond(&p.mu)
	p.ctx, p.cancel = context.WithCancel(context.Background())
	p.rate.Store(math.Float64bits(1))
	p.pass.Store(int64(opts.Passthrough))
	p.hwDevice.Store("")
	p.vp.Store(&videoParams{tb: ffmpeg.Rational{Num: 1, Den: 1}, sar: 1})
	return p
}

var errClosed = errors.New("pipeline: closed")

// Open opens src, a file path or an HTTP(S) URL, which may be an HLS or
// DASH manifest, reads its information and
// starts decoding, paused at the start. Close from another goroutine makes
// it return.
func (p *Pipeline) Open(src string) (*Info, error) {
	return p.OpenSources(Source{Location: src}, nil)
}

// OpenSources opens src as Open does. With audio, it also opens that
// source and plays its first audio track with src's picture: the two are
// demuxed apart on one timeline, as DASH serves them, and their audio
// tracks follow src's, External.
func (p *Pipeline) OpenSources(src Source, audio *Source) (*Info, error) {
	p.openMu.Lock()
	defer p.openMu.Unlock()
	if p.closing.Load() {
		return nil, errClosed
	}
	main, err := p.open(src, 0)
	if err != nil {
		return nil, err
	}
	in := main.in
	p.in = in
	p.info = readInfo(in.Format)
	p.info.Seekable = in.Format.Seekable()
	if p.adaptive != nil && p.adaptive.live.Load() {
		p.info.Live = true
		// The DASH demuxer seeks in no live stream, though it does not say,
		// and FFmpeg 9.1's HLS demuxer leaves a sliding window (with no
		// duration) marked seekable.
		p.info.Seekable = p.info.Seekable && p.adaptive.kind != "dash" && p.info.Duration > 0
		if !p.info.Seekable {
			p.info.Duration = 0 // a sliding window's length is no duration
		}
	}
	p.start = in.Format.StartTime()
	p.externalID = len(in.Format.Streams())

	streams := in.Format.Streams()
	p.videoStream = pickTrack(p.info.Tracks, Video)
	if vs := p.info.Variants(); len(vs) > 1 {
		p.auto = true
		p.videoStream = chooseVariant(vs, p.adaptive.bw.estimate()).ID
	}
	p.audioStream = p.audioFor(p.videoStream, pickTrack(p.info.Tracks, Audio))
	if audio != nil {
		ext, err := p.open(*audio, p.externalID)
		if err != nil {
			return nil, fmt.Errorf("pipeline: external audio: %w", err)
		}
		var tracks []Track
		ai := readInfo(ext.in.Format)
		for _, t := range ai.Tracks {
			if t.Kind == Audio {
				t.ID += ext.base
				t.External = true
				tracks = append(tracks, t)
			}
		}
		if len(tracks) == 0 {
			return nil, errors.New("pipeline: external audio: no audio track")
		}
		p.info.Tracks = append(p.info.Tracks, tracks...)
		if p.info.Duration == 0 {
			p.info.Duration = ai.Duration
		}
		p.audioStream = pickTrack(tracks, Audio)
		p.externalID += len(ext.in.Format.Streams())
	}
	p.subs = map[int]*ffmpeg.Decoder{}
	for _, t := range p.info.Tracks {
		if t.Kind == Subtitle {
			s := streams[t.ID]
			if d, err := ffmpeg.NewDecoder(s.Params(), s.TimeBase(), 1, "", 0); err == nil {
				p.subs[t.ID] = d
				if bitmapSubtitles[t.Codec] {
					p.cues.setBitmap(t.ID)
				}
			}
		}
	}
	p.setDiscards()

	wake := func() {
		p.mu.Lock()
		p.cond.Broadcast()
		p.mu.Unlock()
	}
	p.vq = newPacketQueue(ffmpeg.Rational{Num: 1, Den: 1}, wake)
	p.vq.pool = &p.pkts
	p.aq = newPacketQueue(ffmpeg.Rational{Num: 1, Den: 1}, wake)
	p.aq.pool = &p.pkts
	// The queue, the shown and the retiring frame, the one being decoded
	// and a rotation's scratch frame.
	p.pool = newFramePool(poolFrames)

	var vdec *ffmpeg.Decoder
	if p.videoStream >= 0 {
		p.setVideoParams(p.videoStream)
		vdec, err = p.openVideoDecoder(!p.opts.Software)
		if err != nil {
			p.videoStream = -1
			p.setDiscards()
		}
	}

	p.ring = newAudioRing(p.gen)
	out, _ := p.openOutput(p.ring.fill)
	if out == nil {
		out = audioout.NewNull(48000, 2, p.ring.fill)
	}
	p.dev.Store(&device{out: out})
	p.pcmRate, p.pcmChannels = out.Rate(), out.Channels()
	p.outInfo = Output{Rate: out.Rate(), Channels: out.Channels()}
	p.ring.setFormat(out.Rate(), out.Channels())
	p.outPaused = true
	out.SetPaused(true)
	var adec *ffmpeg.Decoder
	if p.audioStream >= 0 {
		if adec, err = p.openAudioDecoder(p.audioStream); err != nil {
			p.audioStream = -1
			p.setDiscards()
		}
	}

	if p.closing.Load() {
		if vdec != nil {
			vdec.Close()
		}
		if adec != nil {
			adec.Close()
		}
		return nil, errClosed
	}
	p.waitFirst = true
	p.target, p.vdrop = p.start, -1
	p.lastPos = p.start
	p.wall.set(p.start)
	p.wg.Add(2 + len(p.inputs))
	for _, d := range p.inputs {
		go p.demux(d)
	}
	go p.decodeVideo(vdec, p.videoStream)
	go p.decodeAudio(adec, p.audioStream)
	p.opened.Store(true)
	return p.info, nil
}

func (p *Pipeline) openOutput(fill audioout.Fill) (audioout.Output, error) {
	if p.opts.OpenOutput != nil {
		return p.opts.OpenOutput(fill)
	}
	return audioout.Open(fill)
}

func (p *Pipeline) openIEC(f audioout.IEC, fill audioout.FillIEC) (audioout.Output, error) {
	if p.opts.OpenPassthrough != nil {
		return p.opts.OpenPassthrough(f, fill)
	}
	return audioout.OpenIEC(f, fill)
}

// setVideoParams makes track id the one frames are decoded and converted
// for, and the presenter times them by.
func (p *Pipeline) setVideoParams(id int) {
	s := p.in.Format.Streams()[id]
	t := p.track(id)
	p.vp.Store(&videoParams{tb: s.TimeBase(), rot: t.Rotation, sar: t.AspectRatio})
	p.vq.setTimeBase(s.TimeBase())
	p.halfFrame = p.frameDurationOf(id) / 2
	p.lead = min(p.halfFrame, 8*time.Millisecond)
}

// pickTrack is the first default track of kind, or the first of it.
func pickTrack(tracks []Track, kind Kind) int {
	id, def := -1, false
	for _, t := range tracks {
		if t.Kind == kind && (id < 0 || t.Default && !def) {
			id, def = t.ID, t.Default
		}
	}
	return id
}

func (p *Pipeline) track(id int) Track {
	for _, t := range p.info.Tracks {
		if t.ID == id {
			return t
		}
	}
	return Track{}
}

// setDiscards has the demuxers drop the streams nothing decodes.
func (p *Pipeline) setDiscards() {
	for _, d := range p.inputs {
		if d.in == nil {
			continue
		}
		for _, s := range d.in.Format.Streams() {
			i := d.base + s.Index()
			if i == p.videoStream || i == p.audioStream || p.subs[i] != nil {
				s.SetDiscard(ffmpeg.DiscardDefault)
			} else {
				s.SetDiscard(ffmpeg.DiscardAll)
			}
		}
	}
}

func hardwareDevice() string {
	switch runtime.GOOS {
	case "darwin", "ios":
		return "videotoolbox"
	case "windows":
		return "d3d11va"
	case "linux":
		return "vaapi"
	}
	return ""
}

// video is the playing video track's ID, -1 for none.
func (p *Pipeline) video() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.videoStream
}

func (p *Pipeline) openVideoDecoder(hardware bool) (*ffmpeg.Decoder, error) {
	s := p.in.Format.Streams()[p.video()]
	if hardware {
		if dev := hardwareDevice(); dev != "" {
			if d, err := ffmpeg.NewDecoder(s.Params(), s.TimeBase(), 0, dev, extraSurfaces); err == nil {
				p.hwDevice.Store(dev)
				return d, nil
			}
		}
		if p.opts.failHardware != nil {
			d, err := ffmpeg.NewDecoder(s.Params(), s.TimeBase(), 0, "", 0)
			if err == nil {
				d.HWDevice = "test"
				p.hwDevice.Store(d.HWDevice)
			}
			return d, err
		}
	}
	p.hwDevice.Store("")
	return ffmpeg.NewDecoder(s.Params(), s.TimeBase(), 0, "", 0)
}

func (p *Pipeline) openAudioDecoder(id int) (*ffmpeg.Decoder, error) {
	_, s := p.stream(id)
	p.aq.setTimeBase(s.TimeBase())
	return ffmpeg.NewDecoder(s.Params(), s.TimeBase(), 1, "", 0)
}

// HardwareDevice is the device video decodes on, empty for software.
func (p *Pipeline) HardwareDevice() string { return p.hwDevice.Load().(string) }

func (p *Pipeline) emit(e Event) {
	if p.opts.OnEvent != nil && !p.closing.Load() {
		p.opts.OnEvent(e)
	}
}

// Close stops every worker, waits for them and frees everything. It may
// be called while Open runs; no event follows it.
func (p *Pipeline) Close() {
	if p.closing.Swap(true) {
		return
	}
	p.cancel()
	p.mu.Lock()
	for _, d := range p.inputs {
		d.interrupt.Store(true)
	}
	p.cond.Broadcast()
	p.mu.Unlock()
	p.openMu.Lock()
	defer p.openMu.Unlock()
	if p.vq != nil {
		p.vq.close()
		p.aq.close()
	}
	if p.ring != nil {
		p.ring.close()
	}
	if p.pool != nil {
		p.pool.wakeAll()
	}
	if d := p.dev.Load(); d != nil {
		d.out.Close()
	}
	p.wg.Wait()
	p.pkts.close()
	// The audio decoder may have opened another device as it stopped.
	if d := p.dev.Load(); d != nil {
		d.out.Close()
	}
	for _, d := range p.subs {
		d.Close()
	}
	p.cues.close()
	if p.pool != nil {
		p.frames.drain(p.pool)
		p.release(p.shown)
		p.release(p.retired)
		p.shown, p.retired = nil, nil
		p.pool.close()
	}
	p.hist.clear()
	p.stepScaler.Close()
	for _, d := range p.inputs {
		if d.in != nil {
			d.in.Close()
		}
		if d.http != nil {
			d.http.Close()
		}
	}
}

func (p *Pipeline) stopped() bool { return p.closing.Load() }

// Commands. They may be called from any goroutine, but the presenter's
// state they touch belongs to the engine's, where the player calls them.

// SetPaused pauses or resumes playback. Resuming at the end starts over;
// resuming on a frame stepping backward showed decodes again from it.
func (p *Pipeline) SetPaused(paused bool) {
	p.mu.Lock()
	ended := p.ended
	p.paused = paused
	p.mu.Unlock()
	switch {
	case paused:
	case ended:
		p.Seek(0, false)
	case (p.detached || p.filling != 0) && p.shown != nil:
		p.seekTo(p.shown.PTS, true, p.shown.PTS)
	default:
		p.steps = 0
		p.hist.clear()
	}
	p.wall.setRunning(!paused && p.running, p.Rate())
	p.ring.setPaused(paused)
	p.setPausedOutput(paused)
}

// SetAudioOnly stops decoding the picture, as nothing shows it while the
// app plays in the background, or decodes it again, seeking exactly to the
// position so the picture there shows. The sound and the clock go on as
// they were; a source without sound plays nothing while it is on.
func (p *Pipeline) SetAudioOnly(on bool) {
	if p.audioOnly.Swap(on) == on || on || !p.opened.Load() {
		return
	}
	p.mu.Lock()
	again := p.videoStream >= 0 && !p.ended
	p.mu.Unlock()
	if again {
		p.seek(p.Position(), true)
	}
}

// Paused reports whether playback is paused.
func (p *Pipeline) Paused() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.paused
}

// Seek moves to t from the start: to the keyframe at or before it, or
// with exact to the frame showing at t. A source that cannot seek, such as
// a live stream's sliding window, stays where it plays.
func (p *Pipeline) Seek(t time.Duration, exact bool) {
	if p.info.Seekable {
		p.seek(t, exact)
	}
}

// seek is Seek, which on a source that cannot seek still restarts the
// decoders where the demuxer reads.
func (p *Pipeline) seek(t time.Duration, exact bool) {
	if p.info.Duration > 0 {
		t = min(t, p.info.Duration)
	}
	t = max(t, 0) + p.start
	vdrop := time.Duration(-1)
	if exact {
		vdrop = t - p.frameDuration()/2
	}
	p.seekTo(t, exact, vdrop)
}

// seekTo seeks to the media time t, dropping video before vdrop, and
// waits for the first frame to start the clock there.
func (p *Pipeline) seekTo(t time.Duration, exact bool, vdrop time.Duration) {
	gen := p.restart(t, exact, vdrop, nil)
	p.ring.flush(gen, t)
	p.hist.clear()
	p.steps, p.detached, p.filling = 0, false, 0
	p.waitFirst, p.running, p.buffering = true, false, false
	p.target, p.exact, p.vdrop, p.lastPos = t, exact, vdrop, t
	p.smooth.valid = false
	p.wall.set(t)
}

// restart has the demuxer seek to target in a new generation and drops
// the frames queued, returning the generation.
func (p *Pipeline) restart(target time.Duration, exact bool, vdrop time.Duration, back *backFill) uint64 {
	p.mu.Lock()
	p.gen++
	gen := p.gen
	p.genA.Store(gen)
	// A blocking read stops for the seek.
	p.requestSeek(&seekRequest{target: target, exact: exact, vdrop: vdrop, back: back, gen: gen})
	p.ended = false
	p.mu.Unlock()
	p.frames.drain(p.pool)
	p.pool.wakeAll()
	return gen
}

// SetRate sets the speed, 0.25 to 4, keeping the pitch. Audio passing
// through plays as PCM at other rates than 1, so changing to or from 1
// starts its sound again from the position, as SetPassthrough does.
func (p *Pipeline) SetRate(r float64) {
	r = min(max(r, 0.25), 4)
	p.wall.rebase(r)
	old := math.Float64frombits(p.rate.Swap(math.Float64bits(r)))
	if p.opened.Load() && (old == 1) != (r == 1) && Passthrough(p.pass.Load())&p.audioPass() != 0 {
		p.restartAudio()
	}
}

// Rate is the speed.
func (p *Pipeline) Rate() float64 { return math.Float64frombits(p.rate.Load()) }

// SetVolume sets the volume, 0 to 1, and SetMuted silences the sound.
func (p *Pipeline) SetVolume(v float64) { p.ring.setVolume(min(max(v, 0), 1)) }
func (p *Pipeline) SetMuted(m bool)     { p.ring.setMuted(m) }

// SetLoop makes playback start over at the end.
func (p *Pipeline) SetLoop(loop bool) {
	p.mu.Lock()
	p.loop = loop
	p.mu.Unlock()
}

// SetOutputSize is the largest size in pixels the picture is drawn at,
// so frames are converted no larger than that; 0 is the source's size.
func (p *Pipeline) SetOutputSize(w, h int) {
	p.mu.Lock()
	p.outW, p.outH = w, h
	p.mu.Unlock()
}

// VideoTrack is the playing video track's ID, -1 for none.
func (p *Pipeline) VideoTrack() int { return p.video() }

// AudioTrack is the playing audio track's ID, -1 for none.
func (p *Pipeline) AudioTrack() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.audioStream
}

// SelectAudio plays the audio track id, or none for -1, from the current
// position.
func (p *Pipeline) SelectAudio(id int) error {
	if id >= 0 && p.track(id).Kind != Audio {
		return fmt.Errorf("pipeline: no audio track %d", id)
	}
	pos := p.Position()
	p.mu.Lock()
	if id == p.audioStream {
		p.mu.Unlock()
		return nil
	}
	p.audioStream = id
	p.setDiscards()
	p.mu.Unlock()
	p.reopenAudio.Store(true)
	p.seek(pos, true)
	return nil
}

// AddSubtitles adds an SRT, WebVTT or ASS file as a subtitle track, or
// a VobSub .idx, with its .sub beside it, as a track per language.
func (p *Pipeline) AddSubtitles(path string) ([]Track, error) {
	if strings.EqualFold(filepath.Ext(path), ".idx") {
		files, tracks, err := openBitmapFiles(path, p.start)
		if err != nil {
			return nil, err
		}
		for i := range tracks {
			tracks[i].ID = p.newExternalID()
			tracks[i].Title = cmp.Or(tracks[i].Title, baseName(path))
			p.cues.setFile(tracks[i].ID, files[i])
		}
		return tracks, nil
	}
	cues, err := ParseSubtitleFile(path)
	if err != nil {
		return nil, err
	}
	id := p.newExternalID()
	for i := range cues {
		cues[i].Start += p.start
		cues[i].End += p.start
	}
	p.cues.set(id, cues)
	return []Track{{ID: id, Kind: Subtitle, Codec: subtitleCodec(path), External: true, Title: baseName(path)}}, nil
}

func (p *Pipeline) newExternalID() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.externalID++
	return p.externalID - 1
}

// SelectSubtitle chooses the subtitle track whose bitmaps decode, or none
// for -1; text tracks decode whichever is chosen. Choosing an embedded
// bitmap track reads again from the keyframe before the position, as
// SelectAudio does, so the cue showing there decodes.
func (p *Pipeline) SelectSubtitle(id int) {
	old := int(p.subTrack.Swap(int64(id)))
	if old == id {
		return
	}
	p.cues.choose(old)
	if p.subs[id] != nil && bitmapSubtitles[p.track(id).Codec] {
		p.seek(p.Position(), true)
	}
}

// Cues are the subtitle track's cues showing at the current position,
// with times from the start; a bitmap cue's End stays openEnd while it is
// not known.
func (p *Pipeline) Cues(track int) []Cue {
	return p.CuesInto(track, nil)
}

// CuesInto is Cues appending into dst[:0] so callers polling on every display
// frame avoid per-frame slice allocations.
func (p *Pipeline) CuesInto(track int, dst []Cue) []Cue {
	cues := p.cues.atInto(track, p.lastPos, p.vp.Load().rot, dst)
	for i := range cues {
		cues[i].Start -= p.start
		if cues[i].End != openEnd {
			cues[i].End -= p.start
		}
	}
	return cues
}

// Buffered is how far from the start the demuxers have read: the least
// of the inputs being read.
func (p *Pipeline) Buffered() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := time.Duration(-1)
	for _, d := range p.inputs {
		if !p.feeds(d) {
			continue
		}
		v := d.buffered - p.start
		if d.eof && p.info.Duration > 0 {
			v = p.info.Duration
		}
		if b < 0 || v < b {
			b = v
		}
	}
	return max(b, 0)
}

// Position is the playing position from the start, as of the last Tick.
func (p *Pipeline) Position() time.Duration { return max(p.lastPos-p.start, 0) }
