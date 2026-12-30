package pipeline

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"math/bits"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// FFmpeg's DASH demuxer seeks in a representation of numbered segments by
// opening the segment anew, but in one that is a single file by moving the
// demuxer it has, which it cannot move back, breaks when a seek interrupts
// it, and starts over at the file's first byte after a change of variant.
// So a single file with an index, an MP4's sidx or a WebM's Cues, is given
// to it as numbered segments, whose paths under segmentPrefix stand for the
// index's ranges.
const segmentPrefix = mapPrefix + "segments/"

// Limits of the index read from a single file.
const (
	indexProbe   = 64 << 10 // read where the manifest names no range
	maxIndexSize = 4 << 20
	indexReaders = 6 // files read at once
)

// dashFile is a representation that is a single file.
type dashFile struct {
	at       int64  // where its element's children end in the manifest
	url      string // the first BaseURL, resolved
	kind     string // "video", "audio" or "text"
	indexEnd int64  // the end of the index the manifest names, 0 for none
}

// probed reports whether to look for f's index: a subtitle file, which the
// demuxer reads whole, has one only when the manifest names it.
func (f dashFile) probed() bool { return f.kind != "text" || f.indexEnd > 0 }

// indexedFile is a single file served as numbered segments.
type indexedFile struct {
	url      string
	init     []byte // what comes before the index
	segments []fileSegment
	end      time.Duration // the last segment's
}

// fileSegment is a segment's byte range and when it starts.
type fileSegment struct {
	off, end int64
	start    time.Duration
}

// indexFiles reads the indexes of a manifest's single files and has the
// manifest list them as numbered segments. Changing the variant, the
// demuxer takes over a segment's number, so all files of a kind are listed
// or none, and in the same segments.
func (a *adaptiveStream) indexFiles(manifest []byte, files []dashFile) []byte {
	found := make([]*indexedFile, len(files))
	var wg sync.WaitGroup
	slots := make(chan struct{}, indexReaders)
	for i, f := range files {
		if !f.probed() {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			found[i] = a.readIndex(f)
			<-slots
		}()
	}
	wg.Wait()
	whole := map[string]bool{} // the kinds left as single files
	for i, f := range files {
		if f.probed() && found[i] == nil {
			whole[f.kind] = true
			a.unindexed = true
		}
	}
	kinds := map[string][]*indexedFile{}
	for i, f := range files {
		if found[i] != nil && !whole[f.kind] {
			kinds[f.kind] = append(kinds[f.kind], found[i])
		}
	}
	for _, xs := range kinds {
		alignSegments(xs)
	}
	var b bytes.Buffer
	var at int64
	for i, f := range files {
		if found[i] == nil || whole[f.kind] {
			continue
		}
		b.Write(manifest[at:f.at])
		found[i].writeTemplate(&b, len(a.files))
		a.files = append(a.files, found[i])
		at = f.at
	}
	b.Write(manifest[at:])
	return b.Bytes()
}

// readIndex is f's index, or nil when it has none to use, or the server
// ignores byte ranges, where each segment would download all before it.
func (a *adaptiveStream) readIndex(f dashFile) *indexedFile {
	n := f.indexEnd
	if n <= 0 {
		n = indexProbe
	}
	for range 2 {
		if n > maxIndexSize {
			return nil
		}
		head, src, err := a.readRange(f.url, 0, n)
		if err != nil {
			return nil
		}
		parse := parseMP4Index
		if bytes.HasPrefix(head, []byte{0x1a, 0x45, 0xdf, 0xa3}) {
			parse = parseWebMIndex
		}
		x, need := parse(head, src.size)
		if x != nil {
			x.url = f.url
			if !src.ranged || !a.covers(x, src.size) {
				return nil
			}
			return x
		}
		if need <= n {
			return nil
		}
		n = need
	}
	return nil
}

// readRange reads the bytes of url from off to end.
func (a *adaptiveStream) readRange(url string, off, end int64) ([]byte, *segmentSource, error) {
	src, err := newSegmentSource(a.ctx, a.client, url, a.header, off, end, new(bandwidth))
	if err != nil {
		return nil, nil, err
	}
	defer src.Close()
	b, err := io.ReadAll(src)
	return b, src, err
}

// covers reports x's segments being all of the media in its file of size
// bytes, not the first of several indexes'. A box or two may follow them,
// such as an mfra.
func (a *adaptiveStream) covers(x *indexedFile, size int64) bool {
	if len(x.segments) == 0 || size <= 0 {
		return false
	}
	end := x.segments[len(x.segments)-1].end
	for range 3 {
		if end >= size {
			return end == size
		}
		head, _, err := a.readRange(x.url, end, end+8)
		if err != nil || len(head) < 8 {
			return false
		}
		n := binary.BigEndian.Uint32(head)
		switch string(head[4:]) {
		case "styp", "sidx", "moof", "mdat", "emsg", "prft":
			return false
		}
		if n < 8 {
			return n == 0 // to the end of the file
		}
		end += int64(n)
	}
	return false
}

// Segments start together within startDrift, as codecs put their first
// frame at different times, and are no shorter than minSegment.
const (
	startDrift = 100 * time.Millisecond
	minSegment = 500 * time.Millisecond
)

// alignSegments joins the segments of each of xs so that all start at the
// same times, those every one of xs has. Where they drift, the latest is
// what all are given, so a seek finds a segment that starts by its target.
func alignSegments(xs []*indexedFile) {
	starts := make([]time.Duration, 0, len(xs[0].segments))
	for _, s := range xs[0].segments {
		starts = append(starts, s.start)
	}
	end := xs[0].end
	for i, x := range xs {
		end = max(end, x.end)
		segs := x.segments
		nSegs := len(segs)
		k := 0
		shared := starts[:0]
		for j, at := range starts {
			var s time.Duration
			if j == 0 {
				s = segs[0].start
			} else {
				for k < nSegs && segs[k].start < at {
					k++
				}
				idx := k
				if idx == nSegs || idx > 0 && at-segs[idx-1].start < segs[idx].start-at {
					idx--
				}
				s = segs[idx].start
				if i == 0 && at-shared[len(shared)-1] < minSegment || (s-at).Abs() > startDrift {
					continue
				}
			}
			shared = append(shared, max(at, s))
		}
		starts = shared
	}
	// When consecutive aligned start times stay more than 2*startDrift apart,
	// each starts[j] maps to a strictly increasing index idx >= j in every
	// file's segment slice, so x.segments can be overwritten in place safely.
	inPlace := true
	for j := 1; j < len(starts); j++ {
		if starts[j]-starts[j-1] <= 2*startDrift {
			inPlace = false
			break
		}
	}
	for _, x := range xs {
		segs := x.segments
		nSegs := len(segs)
		lastEnd := segs[nSegs-1].end
		var joined []fileSegment
		if inPlace && len(starts) <= len(segs) {
			joined = segs[:0]
		} else {
			joined = make([]fileSegment, 0, len(starts))
		}
		k := 0
		for j, at := range starts {
			s := segs[0]
			if j > 0 {
				for k < nSegs && segs[k].start < at {
					k++
				}
				idx := k
				if idx == nSegs || idx > 0 && at-segs[idx-1].start < segs[idx].start-at {
					idx--
				}
				s = segs[idx]
				joined[j-1].end = s.off
			}
			joined = append(joined, fileSegment{s.off, lastEnd, at})
		}
		x.segments, x.end = joined, end
	}
}

// nearest is the segment that starts nearest to t.
func (x *indexedFile) nearest(t time.Duration) int {
	i := sort.Search(len(x.segments), func(i int) bool { return x.segments[i].start >= t })
	if i == len(x.segments) || i > 0 && t-x.segments[i-1].start < x.segments[i].start-t {
		i--
	}
	return i
}

// ticks is n of a scale of ticks a second as a duration, -1 when that is
// out of reach.
func ticks(n uint64, scale uint32) time.Duration {
	s, rest := n/uint64(scale), n%uint64(scale)
	if s > 1<<31 {
		return -1
	}
	return time.Duration(s)*time.Second + time.Duration(rest*uint64(time.Second)/uint64(scale))
}

// parseMP4Index reads the sidx after the moov at the head of an MP4. need
// is how much of the file it takes when head ends within the sidx.
func parseMP4Index(head []byte, _ int64) (x *indexedFile, need int64) {
	var moov bool
	for off := 0; len(head)-off >= 8; {
		size := int64(binary.BigEndian.Uint32(head[off:]))
		end := int64(off) + size
		switch string(head[off+4 : off+8]) {
		case "moov":
			moov = true
		case "moof", "mdat":
			return nil, 0
		case "sidx":
			if !moov || size < 8 {
				return nil, 0
			}
			if end > int64(len(head)) {
				return nil, end
			}
			x = parseSidx(head[off+8:end], end)
			if x != nil {
				x.init = head[:off]
			}
			return x, 0
		}
		if size < 8 || end > int64(len(head)) {
			return nil, 0
		}
		off = int(end)
	}
	return nil, 0
}

// parseSidx reads a sidx box's body, whose references count from the byte
// at end. It is nil for one that lists other indexes.
func parseSidx(b []byte, end int64) *indexedFile {
	if len(b) < 12 {
		return nil
	}
	x, scale := &indexedFile{}, binary.BigEndian.Uint32(b[8:])
	version := b[0]
	b = b[12:]
	var at, first uint64
	switch {
	case version == 0 && len(b) >= 12:
		at, first = uint64(binary.BigEndian.Uint32(b)), uint64(binary.BigEndian.Uint32(b[4:]))
		b = b[8:]
	case version == 1 && len(b) >= 20:
		at, first = binary.BigEndian.Uint64(b), binary.BigEndian.Uint64(b[8:])
		b = b[16:]
	default:
		return nil
	}
	n := int(binary.BigEndian.Uint16(b[2:]))
	b = b[4:]
	if scale == 0 || at > 1<<62 || first > 1<<62 || n == 0 || len(b) < 12*n {
		return nil
	}
	b = b[:12*n]
	_ = b[len(b)-1]
	x.segments = make([]fileSegment, 0, n)
	scale64 := uint64(scale)
	exactMul := uint64(time.Second)%scale64 == 0
	mul := uint64(time.Second) / scale64
	maxAt := ((uint64(1) << 31) + 1) * scale64
	var curDur time.Duration
	if exactMul && at < maxAt {
		curDur = time.Duration(at * mul)
	} else {
		curDur = ticks(at, scale)
	}
	if curDur < 0 {
		return nil
	}
	off, keyed := end+int64(first), false
	for i := 0; i < len(b); i += 12 {
		size := binary.BigEndian.Uint32(b[i:])
		if size>>31 != 0 {
			return nil
		}
		duration := binary.BigEndian.Uint32(b[i+4:])
		sap := binary.BigEndian.Uint32(b[i+8:])
		at += uint64(duration)
		var nextDur time.Duration
		if exactMul && at < maxAt {
			nextDur = time.Duration(at * mul)
		} else {
			nextDur = ticks(at, scale)
		}
		if nextDur < 0 {
			return nil
		}
		s := fileSegment{off, off + int64(size), curDur}
		curDur = nextDur
		x.end = nextDur
		off = s.end
		// Where the index tells the segments a keyframe starts, the
		// others belong to the one before, so a seek finds its keyframe.
		key := sap>>31 != 0
		if keyed = keyed || key; keyed && !key {
			x.segments[len(x.segments)-1].end = s.end
			continue
		}
		x.segments = append(x.segments, s)
	}
	return x
}

// parseWebMIndex reads the Cues at the head of a WebM file of size bytes,
// each cluster they name starting a segment. need is as parseMP4Index's.
func parseWebMIndex(head []byte, size int64) (x *indexedFile, need int64) {
	id, _, off, end := ebmlElement(head, 0) // the EBML header
	if off < 0 || end < 0 {
		return nil, 0
	}
	id, _, base, _ := ebmlElement(head, end)
	if id != 0x18538067 || base < 0 || size <= 0 {
		return nil, 0
	}
	scale, total := uint64(1e6), 0.0
	for at := base; ; {
		id, start, body, end := ebmlElement(head, at)
		if body < 0 || end < 0 || id == 0x1f43b675 { // a Cluster
			return nil, 0
		}
		if end > int64(len(head)) {
			if id == 0x1c53bb6b {
				return nil, end
			}
			return nil, 0
		}
		switch id {
		case 0x1549a966: // Info
			infoData := head[body:end]
			for ia := int64(0); ; {
				cid, _, cbody, cend := ebmlElement(infoData, ia)
				if cbody < 0 || cend < 0 || cend > int64(len(infoData)) {
					break
				}
				cdata := infoData[cbody:cend]
				switch {
				case cid == 0x2ad7b1: // TimestampScale, in nanoseconds
					scale = ebmlUint(cdata)
				case cid == 0x4489 && len(cdata) == 4: // Duration
					total = float64(math.Float32frombits(uint32(ebmlUint(cdata))))
				case cid == 0x4489 && len(cdata) == 8:
					total = math.Float64frombits(ebmlUint(cdata))
				}
				ia = cend
			}
		case 0x1c53bb6b: // Cues
			cuesData := head[body:end]
			x = &indexedFile{init: head[:start], segments: make([]fileSegment, 0, max(len(cuesData)/16, 8))}
			for ca := 0; ca < len(cuesData); {
				_, cueBody, cueEnd := ebmlElementFast(cuesData, ca)
				if cueBody < 0 || cueEnd < 0 || cueEnd > len(cuesData) {
					break
				}
				cueData := cuesData[cueBody:cueEnd]
				var t, cluster uint64
				for ea := 0; ea < len(cueData); {
					eid, ebody, eend := ebmlElementFast(cueData, ea)
					if ebody < 0 || eend < 0 || eend > len(cueData) {
						break
					}
					switch eid {
					case 0xb3: // CueTime
						t = ebmlUint(cueData[ebody:eend])
					case 0xb7: // CueTrackPositions
						posData := cueData[ebody:eend]
						for pa := 0; pa < len(posData); {
							pid, pbody, pend := ebmlElementFast(posData, pa)
							if pbody < 0 || pend < 0 || pend > len(posData) {
								break
							}
							if pid == 0xf1 { // CueClusterPosition
								cluster = ebmlUint(posData[pbody:pend])
							}
							pa = pend
						}
					}
					ea = eend
				}
				off, at := base+int64(cluster), time.Duration(t*scale)
				if n := len(x.segments); n > 0 {
					last := &x.segments[n-1]
					if off == last.off {
						ca = cueEnd
						continue // another keyframe of the cluster
					}
					if off < last.off || at < last.start {
						return nil, 0
					}
					last.end = off
				}
				if off < end || off >= size || at < 0 {
					return nil, 0
				}
				x.segments = append(x.segments, fileSegment{off, size, at})
				ca = cueEnd
			}
			if len(x.segments) == 0 {
				return nil, 0
			}
			x.end = max(time.Duration(total*float64(scale)), x.segments[len(x.segments)-1].start)
			return x, 0
		}
		at = end
	}
}

// ebmlUint decodes a big-endian unsigned integer from an EBML element's data.
func ebmlUint(data []byte) (v uint64) {
	switch len(data) {
	case 0:
		return 0
	case 1:
		return uint64(data[0])
	case 2:
		return uint64(binary.BigEndian.Uint16(data))
	case 3:
		return uint64(data[0])<<16 | uint64(data[1])<<8 | uint64(data[2])
	case 4:
		return uint64(binary.BigEndian.Uint32(data))
	case 8:
		return binary.BigEndian.Uint64(data)
	default:
		for _, b := range data {
			v = v<<8 | uint64(b)
		}
		return v
	}
}

// ebmlElementFast is an inlinable fast path for 1-byte ID + 1-byte size
// EBML elements inside Cues, falling back to ebmlElement for multi-byte headers.
func ebmlElementFast(b []byte, pos int) (id uint32, body, end int) {
	if pos+1 < len(b) {
		b0, s0 := b[pos], b[pos+1]
		if b0 >= 0x80 && s0 >= 0x80 && s0 != 0xff {
			return uint32(b0), pos + 2, pos + 2 + int(s0&0x7f)
		}
	}
	rid, _, rbody, rend := ebmlElement(b, int64(pos))
	return rid, int(rbody), int(rend)
}

// ebmlElement reads the header of the element at start: where its data
// starts, -1 when b ends before, and ends, -1 when the size is unknown.
func ebmlElement(b []byte, at int64) (id uint32, start, body, end int64) {
	start = at
	nLen := len(b)
	pos := int(at)
	if pos < 0 || pos >= nLen {
		return 0, start, -1, -1
	}
	b0 := b[pos]
	if b0 >= 0x80 {
		id = uint32(b0)
		pos++
		// Fast path for the common 1-byte ID + 1-byte size element (CuePoint/CueTime/CueTrackPositions/CueClusterPosition).
		if pos < nLen {
			if s0 := b[pos]; s0 >= 0x80 {
				pos++
				if s0 == 0xff {
					return id, start, int64(pos), -1
				}
				return id, start, int64(pos), int64(pos) + int64(s0&0x7f)
			}
		}
	} else if b0 >= 0x40 {
		if pos+2 > nLen {
			return 0, start, -1, -1
		}
		id = uint32(b0)<<8 | uint32(b[pos+1])
		pos += 2
	} else {
		if b0 == 0 {
			return 0, start, -1, -1
		}
		n := bits.LeadingZeros8(b0) + 1
		if n > 4 || pos+n > nLen {
			return 0, start, -1, -1
		}
		var v uint32
		for i := range n {
			v = v<<8 | uint32(b[pos+i])
		}
		id = v
		pos += n
	}

	if pos >= nLen {
		return 0, start, -1, -1
	}
	s0 := b[pos]
	if s0 >= 0x80 {
		pos++
		if s0 == 0xff {
			return id, start, int64(pos), -1
		}
		return id, start, int64(pos), int64(pos) + int64(s0&0x7f)
	}
	if s0 >= 0x40 {
		if pos+2 > nLen {
			return 0, start, -1, -1
		}
		sz := int64(s0&0x3f)<<8 | int64(b[pos+1])
		pos += 2
		if sz == 0x3fff {
			return id, start, int64(pos), -1
		}
		return id, start, int64(pos), int64(pos) + sz
	}
	if s0 == 0 {
		return 0, start, -1, -1
	}
	sn := bits.LeadingZeros8(s0) + 1
	if sn > 8 || pos+sn > nLen {
		return 0, start, -1, -1
	}
	var size uint64
	for i := range sn {
		size = size<<8 | uint64(b[pos+i])
	}
	pos += sn
	mask := uint64(1)<<(7*sn) - 1
	size &= mask
	if size == mask {
		return id, start, int64(pos), -1
	}
	return id, start, int64(pos), int64(pos) + int64(size)
}

// writeTemplate writes the SegmentTemplate that lists x, the i-th file.
func (x *indexedFile) writeTemplate(b *bytes.Buffer, i int) {
	b.Grow(160 + len(x.segments)*32)
	buf := b.AvailableBuffer()
	var idxBuf [24]byte
	idxStr := strconv.AppendInt(idxBuf[:0], int64(i), 10)
	buf = append(buf, `<SegmentTemplate timescale="1000000" startNumber="1" initialization="`...)
	buf = append(buf, segmentPrefix...)
	buf = append(buf, idxStr...)
	buf = append(buf, `/init" media="`...)
	buf = append(buf, segmentPrefix...)
	buf = append(buf, idxStr...)
	buf = append(buf, `/$Number$"><SegmentTimeline>`...)
	segs := x.segments
	last := len(segs) - 1
	for j, s := range segs {
		end := x.end
		if j < last {
			end = segs[j+1].start
		}
		startUs := s.start.Microseconds()
		buf = append(buf, `<S t="`...)
		buf = strconv.AppendInt(buf, startUs, 10)
		buf = append(buf, `" d="`...)
		buf = strconv.AppendInt(buf, end.Microseconds()-startUs, 10)
		buf = append(buf, `"/>`...)
	}
	buf = append(buf, "</SegmentTimeline></SegmentTemplate>"...)
	b.Write(buf)
}

// openSegment opens what name, a path after segmentPrefix, stands for.
func (a *adaptiveStream) openSegment(name string) (ffmpeg.Source, error) {
	file, seg, _ := strings.Cut(name, "/")
	i, err := strconv.Atoi(file)
	if err != nil || i < 0 || i >= len(a.files) {
		return nil, fmt.Errorf("dash: no file %q", name)
	}
	x := a.files[i]
	if seg == "init" {
		return &memSource{Reader: bytes.NewReader(x.init)}, nil
	}
	n, err := strconv.Atoi(seg)
	if err != nil || n < 1 || n > len(x.segments) {
		return nil, fmt.Errorf("dash: no segment %q", name)
	}
	s := x.segments[n-1]
	return newSegmentSource(a.ctx, a.client, x.url, a.header, s.off, s.end, &a.bw)
}

// prepareDASH readies the DASH demuxer d for a seek. The demuxer turns off
// the streams that reached their end, for good, so they are turned on
// again. That is all numbered segments need: a seek opens those anew.
//
// In a single file with no index a seek moves the demuxer it has, so that
// is started over at the file's first byte when it cannot go on: after an
// end or an error, or for a track not read before.
func (p *Pipeline) prepareDASH(d *input) {
	f := d.in.Format
	p.mu.Lock()
	p.setDiscards()
	video, audio := p.videoStream, p.audioStream
	p.mu.Unlock()
	if !p.adaptive.unindexed || !d.broken && video == d.video && audio == d.audio {
		return
	}
	pkt := ffmpeg.NewPacket()
	defer pkt.Free()
	if d.broken {
		// Reading with every stream off closes their demuxers.
		for _, s := range f.Streams() {
			s.SetDiscard(ffmpeg.DiscardAll)
		}
		for f.ReadPacket(pkt) == nil {
			pkt.Unref()
		}
		// One that an interrupt stopped opening left its file open where
		// it read, which opening it again reads on from.
		d.in.RewindOpened()
		p.mu.Lock()
		p.setDiscards()
		p.mu.Unlock()
	}
	// The next read opens those turned on, which a seek leaves closed.
	d.broken = f.ReadPacket(pkt) != nil
	d.video, d.audio = video, audio
}

// fileSource is a file read whole, from its start, which a seek may move
// back in by downloading it anew from there. An MP4's sidx boxes read as
// free space: by them the demuxer's seeks at times pass over the fragment
// they are for.
type fileSource struct {
	*segmentSource
	a    *adaptiveStream
	next int64   // where the next box starts, -1 once it cannot tell
	sidx []int64 // where the sidx boxes read start
}

func (s *fileSource) Read(p []byte) (n int, err error) {
	at := s.pos
	switch {
	case at == s.next && len(p) >= 16:
		n, err = io.ReadFull(s.segmentSource, p[:16])
		if n > 0 {
			err = nil
		}
		s.box(at, p[:n])
	case at < s.next:
		p = p[:min(int64(len(p)), s.next-at)]
		fallthrough
	default:
		n, err = s.segmentSource.Read(p)
	}
	for _, box := range s.sidx {
		for i := max(box+4, at); i < min(box+8, at+int64(n)); i++ {
			p[i-at] = "free"[i-box-4]
		}
	}
	return n, err
}

// box takes the header of the box at at.
func (s *fileSource) box(at int64, b []byte) {
	s.next = -1
	if len(b) < 8 || at == 0 && string(b[4:8]) != "ftyp" {
		return
	}
	if string(b[4:8]) == "sidx" {
		s.sidx = append(s.sidx, at)
	}
	size := int64(binary.BigEndian.Uint32(b))
	if size == 1 && len(b) == 16 {
		size = int64(binary.BigEndian.Uint64(b[8:]))
	}
	if size >= 8 {
		s.next = at + size
	}
}

func (s *fileSource) Seek(off int64, whence int) (int64, error) {
	at, err := s.segmentSource.Seek(off, whence)
	if err == nil || whence != io.SeekStart || off < 0 {
		return at, err
	}
	src, err := newSegmentSource(s.a.ctx, s.a.client, s.url, s.a.header, off, 0, &s.a.bw)
	if err != nil {
		return 0, err
	}
	s.segmentSource.Close()
	s.segmentSource = src
	return off, nil
}
