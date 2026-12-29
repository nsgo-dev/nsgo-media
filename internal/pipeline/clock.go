package pipeline

import (
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/audioout"
)

// wallClock is the clock without audio: a media time running from a
// monotonic instant at the rate, frozen while stopped.
type wallClock struct {
	mu      sync.Mutex
	base    time.Duration
	at      time.Time
	running bool
	rate    float64
}

func (c *wallClock) now() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nowLocked()
}

func (c *wallClock) nowLocked() time.Duration {
	if !c.running {
		return c.base
	}
	return c.base + time.Duration(float64(time.Since(c.at))*c.rate)
}

func (c *wallClock) set(t time.Duration) {
	c.mu.Lock()
	c.base, c.at = t, time.Now()
	c.mu.Unlock()
}

func (c *wallClock) setRunning(running bool, rate float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if running == c.running {
		return
	}
	c.base, c.at = c.nowLocked(), time.Now()
	c.running, c.rate = running, rate
}

func (c *wallClock) rebase(rate float64) {
	c.mu.Lock()
	c.base, c.at = c.nowLocked(), time.Now()
	c.rate = rate
	c.mu.Unlock()
}

// chunk is decoded audio at the device's rate and channels, or an IEC
// 61937 burst. perFrame is the media time each device frame plays, which
// the rate stretches.
type chunk struct {
	samples  []float32
	data     []byte // a burst's frames of 16-bit words, instead of samples
	off      int    // frames already played
	pts      time.Duration
	perFrame float64 // nanoseconds
	media    bool    // a burst of the media, not a pause, which holds the time at perFrame 0
	silent   bool    // a burst sent as pauses, muted
	pooled   bool    // samples came from audioRing.freeBufs and may be recycled
}

func (c *chunk) frames(ch int) int {
	if c.data != nil {
		return len(c.data)/(2*ch) - c.off
	}
	return len(c.samples)/ch - c.off
}

// span maps device frames [dev, dev+n) to media time from pts, perFrame
// nanoseconds each; perFrame 0 holds pts, as silence does unless the media
// has no sound there.
type span struct {
	dev      int64
	n        int64
	pts      time.Duration
	perFrame float64
}

func (s span) end() time.Duration { return s.pts + time.Duration(float64(s.n)*s.perFrame) }

// audioRing is the decoded audio between the audio decoder and the
// device, and the timeline of what the device played, which is the clock.
type audioRing struct {
	mu         sync.Mutex
	cond       *sync.Cond
	rate, ch   int
	chunks     []chunk
	chunkHead  int
	chunkCount int
	freeBufs   [][]float32 // recycled pooled sample slices
	frames     int         // frames queued
	capacity   int
	waiters    int // push goroutines blocked on capacity
	gen        uint64
	written    int64 // device frames filled
	spans      []span
	last       int64         // the device frame after the last with the generation's sound
	hold       time.Duration // the media time silence holds, or goes on from
	skipTo     time.Duration // media before this is dropped, -1 for none
	running    bool          // whether filling plays the queue
	paused     bool
	eof        bool // the decoder queued the generation's last samples
	starved    bool // filling ran out while running
	// silent is the media having no sound after the queue's: silence there
	// passes media time at speed instead of holding it.
	silent  bool
	speed   float64
	passing bool // such silence was the last filled
	volume  float32
	muted   bool
	closed  bool

	// An IEC 61937 stream's: bursts play whole, gaps are pause bursts.
	iec       *audioout.IEC
	pause     []byte // a pause burst
	pauseTile []byte // repeated pause bursts for fast silent-fill copies
	burst     chunk  // the burst being sent
}

func newAudioRing(gen uint64) *audioRing {
	r := &audioRing{
		chunks: make([]chunk, 32),
		spans:  make([]span, 0, 8),
		volume: 1,
		skipTo: -1,
		rate:   48000,
		ch:     2,
		gen:    gen,
		speed:  1,
	}
	r.cond = sync.NewCond(&r.mu)
	return r
}

func (r *audioRing) growChunksLocked() {
	old := r.chunks
	n := len(old)
	next := make([]chunk, max(n*2, 32))
	if r.chunkCount > 0 {
		first := min(r.chunkCount, n-r.chunkHead)
		copy(next, old[r.chunkHead:r.chunkHead+first])
		if first < r.chunkCount {
			copy(next[first:], old[:r.chunkCount-first])
		}
	}
	r.chunks = next
	r.chunkHead = 0
}

func (r *audioRing) recycleLocked(c *chunk) {
	if c.pooled && cap(c.samples) > 0 && cap(c.samples) <= 65536 && len(r.freeBufs) < 32 {
		r.freeBufs = append(r.freeBufs, c.samples[:0])
	}
}

func (r *audioRing) popChunkLocked() {
	c := &r.chunks[r.chunkHead]
	r.recycleLocked(c)
	*c = chunk{}
	r.chunkHead = (r.chunkHead + 1) & (len(r.chunks) - 1)
	r.chunkCount--
}

func (r *audioRing) clearChunksLocked() {
	if len(r.chunks) > 0 {
		mask := len(r.chunks) - 1
		for i := range r.chunkCount {
			idx := (r.chunkHead + i) & mask
			r.recycleLocked(&r.chunks[idx])
			r.chunks[idx] = chunk{}
		}
	}
	r.chunkHead, r.chunkCount, r.frames = 0, 0, 0
}

// copySamples copies src into a recycled sample buffer owned by the ring.
func (r *audioRing) copySamples(src []float32) []float32 {
	var buf []float32
	r.mu.Lock()
	if n := len(r.freeBufs); n > 0 {
		buf = r.freeBufs[n-1]
		r.freeBufs[n-1] = nil
		r.freeBufs = r.freeBufs[:n-1]
	}
	r.mu.Unlock()
	if cap(buf) < len(src) {
		buf = make([]float32, len(src))
	} else {
		buf = buf[:len(src)]
	}
	copy(buf, src)
	return buf
}

func (r *audioRing) setFormat(rate, ch int) {
	r.mu.Lock()
	r.rate, r.ch = rate, ch
	r.capacity = rate * 3 / 10 // 300 ms
	r.mu.Unlock()
}

// reset makes the ring a new device's, of rate and ch, carrying f's IEC
// 61937 stream unless it is nil: the device has filled nothing yet, and
// the clock holds where the flush put it.
func (r *audioRing) reset(rate, ch int, f *audioout.IEC) {
	r.mu.Lock()
	r.rate, r.ch = rate, ch
	r.capacity = rate * 3 / 10
	r.iec, r.pause, r.pauseTile, r.burst = f, nil, nil, chunk{}
	if f != nil {
		r.pause = pauseUnit(f)
		step := 64 * len(r.pause)
		r.pauseTile = make([]byte, step+len(r.pause))
		for off := 0; off < len(r.pauseTile); off += len(r.pause) {
			copy(r.pauseTile[off:], r.pause)
		}
	}
	r.clearChunksLocked()
	r.written, r.last = 0, 0
	r.spans = append(r.spans[:0], span{pts: r.hold})
	r.cond.Broadcast()
	r.mu.Unlock()
}

// push queues samples of gen, waiting while the ring is full. It returns
// false when gen is stale or the ring closed.
func (r *audioRing) push(gen uint64, c chunk) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frames >= r.capacity && r.gen == gen && !r.closed {
		r.waiters++
		for r.frames >= r.capacity && r.gen == gen && !r.closed {
			r.cond.Wait()
		}
		r.waiters--
	}
	if r.gen != gen || r.closed {
		r.recycleLocked(&c)
		return false
	}
	if r.chunkCount == len(r.chunks) {
		r.growChunksLocked()
	}
	mask := len(r.chunks) - 1
	r.chunks[(r.chunkHead+r.chunkCount)&mask] = c
	r.chunkCount++
	r.frames += c.frames(r.ch)
	return true
}

func (r *audioRing) setEOF(gen uint64) {
	r.mu.Lock()
	if r.gen == gen {
		r.eof = true
	}
	r.mu.Unlock()
}

// flush drops the queue for a seek to t: the device plays silence holding
// t until the new generation's samples come.
func (r *audioRing) flush(gen uint64, t time.Duration) {
	r.mu.Lock()
	r.gen = gen
	r.clearChunksLocked()
	r.eof, r.starved, r.running, r.silent = false, false, false, false
	r.last, r.passing = 0, false
	r.hold, r.skipTo = t, -1
	r.spans = append(r.spans[:0], span{dev: r.written, pts: t})
	// The burst being sent goes on to its end, holding the clock.
	r.burst.media, r.burst.perFrame = false, 0
	r.cond.Broadcast()
	r.mu.Unlock()
}

// start plays the queue from media time t, where the clock is until the
// device plays it, dropping what comes before it.
func (r *audioRing) start(t time.Duration) {
	r.mu.Lock()
	r.running, r.starved = true, false
	r.hold, r.skipTo = t, t
	r.spans = append(r.spans[:0], span{dev: r.written, pts: t})
	r.mu.Unlock()
}

// stop holds the clock where it is and plays silence, for buffering.
func (r *audioRing) stop() {
	r.mu.Lock()
	r.running = false
	r.mu.Unlock()
}

// setSilent tells whether the media has no sound after the queue's, and the
// rate its silence plays at.
func (r *audioRing) setSilent(silent bool, speed float64) {
	r.mu.Lock()
	r.silent, r.speed = silent, speed
	r.mu.Unlock()
}

// gap is the device frames of silence before c, whose sound comes later
// than where the queue is. A difference the clock eases over begins none.
func (r *audioRing) gap(c *chunk) int {
	if d := c.pts - r.hold; d > maxClockDrift || r.passing && d > 0 {
		return int(float64(d) / r.silence())
	}
	return 0
}

// silence is the media time a device frame of it passes, in nanoseconds.
func (r *audioRing) silence() float64 { return float64(time.Second) / float64(r.rate) * r.speed }

func (r *audioRing) setPaused(p bool) {
	r.mu.Lock()
	r.paused = p
	r.mu.Unlock()
}

func (r *audioRing) setVolume(v float64) {
	r.mu.Lock()
	r.volume = float32(v)
	r.mu.Unlock()
}

func (r *audioRing) setMuted(m bool) {
	r.mu.Lock()
	r.muted = m
	r.mu.Unlock()
}

func (r *audioRing) close() {
	r.mu.Lock()
	r.closed = true
	r.clearChunksLocked()
	r.freeBufs = nil
	r.cond.Broadcast()
	r.mu.Unlock()
}

// status is what the presenter reads: the queued time, the first queued
// media time, whether the generation's samples all came, and whether
// filling ran out since the last call.
func (r *audioRing) status() (queued time.Duration, first time.Duration, haveFirst, eof, starved bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	starved, r.starved = r.starved, false
	if r.chunkCount > 0 {
		first, haveFirst = r.chunks[r.chunkHead].pts, true
	}
	return time.Duration(r.frames) * time.Second / time.Duration(max(r.rate, 1)), first, haveFirst, r.eof, starved
}

// drained reports the generation's last sample played: the queue is empty
// after its end and the device played it all.
func (r *audioRing) drained(played int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.eof && r.chunkCount == 0 && played >= r.last
}

// fill is the device's Fill: it plays the queue while running and not
// paused, and records what each device frame plays.
func (r *audioRing) fill(dst []float32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.iec != nil {
		clear(dst) // a PCM device closing as the ring changed
		return
	}
	ch := r.ch
	total := len(dst) / ch
	i := 0
	if r.running && !r.paused && !r.closed {
		gain := r.volume
		if r.muted {
			gain = 0
		}
		for i < total && r.chunkCount > 0 {
			c := &r.chunks[r.chunkHead]
			if r.skipTo >= 0 {
				// Drop what precedes skipTo, as after a step or a seek.
				if c.perFrame > 0 && c.pts < r.skipTo {
					skip := int(float64(r.skipTo-c.pts) / c.perFrame)
					if skip >= c.frames(ch) {
						r.frames -= c.frames(ch)
						r.popChunkLocked()
						continue
					}
					c.off += skip
					c.pts += time.Duration(float64(skip) * c.perFrame)
					r.frames -= skip
				}
				r.skipTo = -1
			}
			if n := min(total-i, r.gap(c)); n > 0 {
				clear(dst[i*ch : (i+n)*ch])
				r.pass(int64(i), n, r.silence())
				i += n
				continue
			}
			n := min(total-i, c.frames(ch))
			src := c.samples[c.off*ch : (c.off+n)*ch]
			out := dst[i*ch : (i+n)*ch]
			switch gain {
			case 1:
				copy(out, src)
			case 0:
				clear(out)
			default:
				if len(src) > 0 {
					_ = out[len(src)-1]
					k := 0
					for ; k+7 < len(src); k += 8 {
						out[k] = src[k] * gain
						out[k+1] = src[k+1] * gain
						out[k+2] = src[k+2] * gain
						out[k+3] = src[k+3] * gain
						out[k+4] = src[k+4] * gain
						out[k+5] = src[k+5] * gain
						out[k+6] = src[k+6] * gain
						out[k+7] = src[k+7] * gain
					}
					for ; k < len(src); k++ {
						out[k] = src[k] * gain
					}
				}
			}
			r.addSpan(span{dev: r.written + int64(i), n: int64(n), pts: c.pts, perFrame: c.perFrame})
			c.off += n
			c.pts += time.Duration(float64(n) * c.perFrame)
			r.hold = c.pts
			r.frames -= n
			i += n
			r.last, r.passing = r.written+int64(i), false
			if c.frames(ch) == 0 {
				r.popChunkLocked()
			}
		}
		if i < total && r.silent {
			clear(dst[i*ch:])
			r.pass(int64(i), total-i, r.silence())
			i = total
		} else if i < total && !r.eof {
			r.starved = true
		}
		if r.waiters > 0 {
			r.cond.Broadcast()
		}
	}
	if i < total {
		clear(dst[i*ch:])
		r.pass(int64(i), total-i, 0)
	}
	r.written += int64(total)
}

// pass records n frames of silence, off after those written, each passing
// perFrame of media time. Sound of a time that passed is late, and dropped.
func (r *audioRing) pass(off int64, n int, perFrame float64) {
	s := span{dev: r.written + off, n: int64(n), pts: r.hold, perFrame: perFrame}
	r.addSpan(s)
	if perFrame > 0 {
		r.hold, r.passing = s.end(), true
		r.skipTo = r.hold
	}
}

func (r *audioRing) addSpan(s span) {
	if k := len(r.spans) - 1; k >= 0 {
		last := &r.spans[k]
		if last.dev+last.n == s.dev && last.perFrame == s.perFrame &&
			absDur(last.end()-s.pts) < time.Millisecond {
			last.n += s.n
			return
		}
	}
	r.spans = append(r.spans, s)
}

// fillIEC is an IEC 61937 device's fill: it sends the queued bursts
// while running and not paused, each to its end, and pause bursts in
// between. Muted, or at no volume, a burst's time passes in pause bursts,
// as its bits cannot be made quieter; muting takes effect at the next
// burst, so none is cut.
func (r *audioRing) fillIEC(dst []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.iec == nil {
		clear(dst)
		return
	}
	fb := 2 * r.ch // bytes a carrier frame
	total := len(dst) / fb
	play := r.running && !r.paused && !r.closed
	silent := r.muted || r.volume == 0
	for i := 0; i < total; {
		if r.burst.frames(r.ch) <= 0 {
			r.burst = r.nextBurst(play)
			r.burst.silent = r.burst.media && silent
		}
		b := &r.burst
		n := min(total-i, b.frames(r.ch))
		out := dst[i*fb : (i+n)*fb]
		if b.silent {
			off := (b.off * fb) % len(r.pause)
			step := len(r.pauseTile) - len(r.pause)
			tile := r.pauseTile[off : off+step]
			for pos := 0; pos < len(out); {
				pos += copy(out[pos:], tile)
			}
		} else {
			copy(out, b.data[b.off*fb:])
		}
		if b.media {
			pts := b.pts + time.Duration(float64(b.off)*b.perFrame)
			r.addSpan(span{dev: r.written + int64(i), n: int64(n), pts: pts, perFrame: b.perFrame})
			r.hold = pts + time.Duration(float64(n)*b.perFrame)
			r.last, r.passing = r.written+int64(i+n), false
		} else {
			r.pass(int64(i), n, b.perFrame)
		}
		b.off += n
		i += n
	}
	r.written += int64(total)
	if r.waiters > 0 {
		r.cond.Broadcast()
	}
}

// nextBurst takes the next queued burst, dropping those before skipTo,
// or makes a pause burst when there is none yet or play is false.
func (r *audioRing) nextBurst(play bool) chunk {
	if play {
		for r.chunkCount > 0 {
			c := r.chunks[r.chunkHead]
			late := r.skipTo >= 0 && c.pts+burstDuration(&c, r.ch) <= r.skipTo
			if !late && r.gap(&c) > 0 {
				return chunk{data: r.pause, perFrame: r.silence()}
			}
			r.popChunkLocked()
			r.frames -= c.frames(r.ch)
			if late {
				continue
			}
			r.skipTo = -1
			c.media = true
			return c
		}
		if r.silent {
			return chunk{data: r.pause, perFrame: r.silence()}
		}
		if !r.eof {
			r.starved = true
		}
	}
	return chunk{data: r.pause}
}

// position is the media time the device's frame played is at, trimming
// the timeline before it.
func (r *audioRing) position(played int64) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.spans) == 0 {
		return r.hold
	}
	k := 0
	for k+1 < len(r.spans) && r.spans[k+1].dev <= played {
		k++
	}
	if k > 0 {
		n := copy(r.spans, r.spans[k:])
		r.spans = r.spans[:n]
	}
	s := r.spans[0]
	if played <= s.dev {
		return s.pts
	}
	return s.pts + time.Duration(float64(min(played-s.dev, s.n))*s.perFrame)
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
