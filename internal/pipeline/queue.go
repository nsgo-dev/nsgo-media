package pipeline

import (
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// item is what a packet queue carries: a packet, or a marker that the
// stream ended or that a seek flushed what came before.
type item struct {
	pkt   *ffmpeg.Packet
	gen   uint64
	flush bool
	eof   bool
	// target, exact, vdrop and back are a flush's seek: what the
	// decoders drop, as seekRequest says.
	target time.Duration
	exact  bool
	vdrop  time.Duration
	back   *backFill
}

// packetPool recycles unreferenced FFmpeg packets across the demuxer and
// decoders so steady-state playback avoids per-packet C malloc/free calls.
type packetPool struct {
	mu   sync.Mutex
	free []*ffmpeg.Packet
}

func (p *packetPool) get() *ffmpeg.Packet {
	p.mu.Lock()
	if n := len(p.free); n > 0 {
		pkt := p.free[n-1]
		p.free[n-1] = nil
		p.free = p.free[:n-1]
		p.mu.Unlock()
		return pkt
	}
	p.mu.Unlock()
	return ffmpeg.NewPacket()
}

func (p *packetPool) put(pkt *ffmpeg.Packet) {
	if pkt == nil {
		return
	}
	pkt.Unref()
	p.mu.Lock()
	if len(p.free) < 64 {
		p.free = append(p.free, pkt)
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()
	pkt.Free()
}

func (p *packetPool) close() {
	p.mu.Lock()
	pkts := p.free
	p.free = nil
	p.mu.Unlock()
	for _, pkt := range pkts {
		pkt.Free()
	}
}

// packetQueue is one stream's packets between the demuxer and its
// decoder. The demuxer bounds all queues together (see demux), so put
// never waits; get waits for a packet or for the queue to close.
type packetQueue struct {
	mu      sync.Mutex
	cond    *sync.Cond
	ring    []item
	headIdx int
	count   int
	waiters int
	bytes   int
	n       int // packets, not markers
	tb      ffmpeg.Rational
	// head and tail are the first queued packet's timestamp and the
	// latest one's, in tb, which give the time the queue holds.
	head, tail int64
	flushed    uint64 // the latest flush's generation, at first the pipeline's
	closed     bool
	// wake is called after a get, so the demuxer can read more.
	wake func()
	pool *packetPool
}

func newPacketQueue(tb ffmpeg.Rational, wake func()) *packetQueue {
	q := &packetQueue{
		ring:    make([]item, 64),
		tb:      tb,
		wake:    wake,
		head:    ffmpeg.NoPTS,
		flushed: 1,
	}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *packetQueue) growLocked() {
	old := q.ring
	n := len(old)
	next := make([]item, max(n*2, 64))
	if q.count > 0 {
		first := min(q.count, n-q.headIdx)
		copy(next, old[q.headIdx:q.headIdx+first])
		if first < q.count {
			copy(next[first:], old[:q.count-first])
		}
	}
	q.ring = next
	q.headIdx = 0
}

func (q *packetQueue) releaseItem(it item) {
	if it.pkt == nil {
		return
	}
	if q.pool != nil {
		q.pool.put(it.pkt)
		return
	}
	it.pkt.Free()
}

func (q *packetQueue) put(it item) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		q.releaseItem(it)
		return
	}
	if it.pkt != nil {
		q.bytes += it.pkt.Size()
		q.n++
		if ts := packetTime(it.pkt); ts != ffmpeg.NoPTS {
			if q.head == ffmpeg.NoPTS {
				q.head, q.tail = ts, ts
			}
			q.tail = max(q.tail, ts)
		}
	}
	if q.count == len(q.ring) {
		q.growLocked()
	}
	mask := len(q.ring) - 1
	q.ring[(q.headIdx+q.count)&mask] = it
	q.count++
	if q.waiters > 0 {
		q.cond.Signal()
	}
	q.mu.Unlock()
}

// flush drops every packet and queues a flush marker for its generation,
// unless a later one flushed already.
func (q *packetQueue) flush(marker item) {
	q.mu.Lock()
	if marker.gen < q.flushed {
		q.mu.Unlock()
		return
	}
	q.flushed = marker.gen
	mask := len(q.ring) - 1
	for i := range q.count {
		idx := (q.headIdx + i) & mask
		q.releaseItem(q.ring[idx])
		q.ring[idx] = item{}
	}
	q.headIdx, q.count = 0, 0
	q.bytes, q.n, q.head, q.tail = 0, 0, ffmpeg.NoPTS, 0
	if !q.closed {
		q.ring[0] = marker
		q.count = 1
	}
	if q.waiters > 0 {
		q.cond.Signal()
	}
	q.mu.Unlock()
}

// get waits for the next item; ok is false once the queue is closed.
func (q *packetQueue) get() (it item, ok bool) {
	q.mu.Lock()
	if q.count == 0 && !q.closed {
		q.waiters++
		for q.count == 0 && !q.closed {
			q.cond.Wait()
		}
		q.waiters--
	}
	if q.closed {
		q.mu.Unlock()
		return item{}, false
	}
	mask := len(q.ring) - 1
	it = q.ring[q.headIdx]
	q.ring[q.headIdx] = item{}
	q.headIdx = (q.headIdx + 1) & mask
	q.count--
	if it.pkt != nil {
		q.bytes -= it.pkt.Size()
		q.n--
		q.head = ffmpeg.NoPTS
		for i := range q.count {
			if next := q.ring[(q.headIdx+i)&mask]; next.pkt != nil {
				q.head = packetTime(next.pkt)
				break
			}
		}
	}
	q.mu.Unlock()
	if q.wake != nil {
		q.wake()
	}
	return it, true
}

// stats are the queue's packets, bytes and the time they span.
func (q *packetQueue) stats() (n, bytes int, dur time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	n = q.n
	if n > 0 && q.head != ffmpeg.NoPTS && q.tail > q.head {
		dur = q.tb.Duration(q.tail - q.head)
	}
	return n, q.bytes, dur
}

// absent reports q holding nothing in the generation gen while other,
// read from the same input, holds so much that q's track has nothing there.
func (q *packetQueue) absent(other *packetQueue, gen uint64) bool {
	if q.holds(gen) {
		return false
	}
	other.mu.Lock()
	flushed := other.flushed
	other.mu.Unlock()
	_, bytes, dur := other.stats()
	return flushed == gen && (dur >= absentTime || bytes > maxQueueBytes)
}

// holds reports q holding packets, or having yet to flush for gen.
func (q *packetQueue) holds(gen uint64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.n > 0 || q.flushed != gen
}

// setTimeBase changes the time base, for a queue whose stream changed.
func (q *packetQueue) setTimeBase(tb ffmpeg.Rational) {
	q.mu.Lock()
	q.tb = tb
	q.mu.Unlock()
}

// packetTime is a packet's presentation time, or its decoding time.
func packetTime(p *ffmpeg.Packet) int64 {
	if ts := p.PTS(); ts != ffmpeg.NoPTS {
		return ts
	}
	return p.DTS()
}

func (q *packetQueue) close() {
	q.mu.Lock()
	q.closed = true
	if len(q.ring) > 0 {
		mask := len(q.ring) - 1
		for i := range q.count {
			idx := (q.headIdx + i) & mask
			q.releaseItem(q.ring[idx])
			q.ring[idx] = item{}
		}
	}
	q.headIdx, q.count = 0, 0
	q.ring = nil
	q.cond.Broadcast()
	q.mu.Unlock()
}
