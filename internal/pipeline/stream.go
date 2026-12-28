package pipeline

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// FFmpeg is built without network protocols, and its HLS and DASH
// demuxers open only URLs of a protocol it has. So an adaptive stream's
// URLs reach FFmpeg as paths under mapPrefix, which it takes for files and
// resolves relative references against like URLs, and its io_open hands
// every one back to Go: /nsgo-media/https/example.com/live/index.m3u8 is
// https://example.com/live/index.m3u8. Manifests are rewritten so that
// every absolute or root-relative reference in them is such a path.
const mapPrefix = "/nsgo-media/"

// Limits of what an adaptive stream reads into memory.
const (
	maxManifestSize  = 16 << 20
	maxSegmentBuffer = 2 << 20 // a segment read ahead of the demuxer
	sampleBytes      = 1 << 20 // the most a bandwidth sample spans
)

// mapURL is the path FFmpeg sees for an absolute HTTP(S) URL. It works on
// the string, so DASH templates such as $Number%05d$ pass unchanged.
func mapURL(u string) string {
	scheme, rest, ok := strings.Cut(u, "://")
	if !ok {
		return u
	}
	return mapPrefix + strings.ToLower(scheme) + "/" + rest
}

// unmapURL is the URL behind a path mapURL made.
func unmapURL(p string) (string, bool) {
	rest, ok := strings.CutPrefix(p, mapPrefix)
	if !ok {
		return "", false
	}
	scheme, rest, ok := strings.Cut(rest, "/")
	if !ok || scheme != "http" && scheme != "https" || rest == "" {
		return "", false
	}
	return scheme + "://" + rest, true
}

// manifestKind tells what a response holds from its URL and media type:
// "hls", "dash", or empty for media.
func manifestKind(url, contentType string) string {
	ct := strings.ToLower(contentType)
	switch {
	case strings.Contains(ct, "mpegurl"):
		return "hls"
	case strings.Contains(ct, "dash+xml"):
		return "dash"
	}
	u, _, _ := strings.Cut(url, "?")
	switch strings.ToLower(path.Ext(u)) {
	case ".m3u8", ".m3u":
		return "hls"
	case ".mpd":
		return "dash"
	}
	return ""
}

// demuxerOptions are the HLS and DASH demuxers' options for mapped URLs:
// the paths' extensions are the URLs', which need not be media's.
var demuxerOptions = map[string]map[string]string{
	"hls":  {"allowed_extensions": "ALL", "allowed_segment_extensions": "ALL", "extension_picky": "0"},
	"dash": {"allowed_extensions": "ALL"},
}

// adaptiveStream opens an HLS or DASH stream's resources for FFmpeg and
// measures how fast its segments arrive.
type adaptiveStream struct {
	ctx    context.Context
	kind   string // "hls" or "dash"
	client *http.Client
	header http.Header // what every request sends
	// live is set once a manifest shows a stream without an end.
	live atomic.Bool
	bw   bandwidth
	// files are the DASH representations served as numbered segments, and
	// unindexed is set when others stay single files. Both are set before
	// the demuxer opens.
	files     []*indexedFile
	unindexed bool
}

func newAdaptiveStream(ctx context.Context, client *http.Client, kind string, header http.Header) *adaptiveStream {
	return &adaptiveStream{ctx: ctx, client: client, kind: kind, header: header.Clone()}
}

// manifest reads a manifest's body and rewrites its references against
// the URL it came from.
func (a *adaptiveStream) manifest(body io.Reader, from string) (*memSource, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxManifestSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxManifestSize {
		return nil, errors.New("http: manifest too large")
	}
	var live bool
	if a.kind == "hls" {
		data, live = rewriteHLS(data, from)
	} else {
		var files []dashFile
		data, live, files, err = rewriteDASH(data, from)
		if err != nil {
			return nil, err
		}
		if !live && len(files) > 0 {
			data = a.indexFiles(data, files)
		}
	}
	if live {
		a.live.Store(true)
	}
	return &memSource{Reader: bytes.NewReader(data)}, nil
}

// open is the demuxer's io_open: a manifest it reloads, a segment, an
// initialization section or a key.
func (a *adaptiveStream) open(name string, opts map[string]string) (ffmpeg.Source, error) {
	if rest, ok := strings.CutPrefix(name, segmentPrefix); ok {
		return a.openSegment(rest)
	}
	var key, iv []byte
	if rest, ok := strings.CutPrefix(name, "crypto"); ok && len(rest) > 0 && (rest[0] == ':' || rest[0] == '+') {
		name = rest[1:]
		var err error
		if key, err = hex.DecodeString(opts["key"]); err != nil || len(key) != 16 {
			return nil, errors.New("hls: bad AES-128 key")
		}
		if iv, err = hex.DecodeString(opts["iv"]); err != nil || len(iv) != 16 {
			return nil, errors.New("hls: bad AES-128 IV")
		}
	}
	u, ok := unmapURL(name)
	if !ok {
		return nil, fmt.Errorf("%s: cannot open %q", a.kind, name)
	}
	off, _ := strconv.ParseInt(opts["offset"], 10, 64)
	end, _ := strconv.ParseInt(opts["end_offset"], 10, 64)
	seg, err := newSegmentSource(a.ctx, a.client, u, a.header, max(off, 0), end, &a.bw)
	if err != nil {
		return nil, err
	}
	if manifestKind(seg.finalURL, seg.contentType) != "" {
		defer seg.Close()
		return a.manifest(seg, seg.finalURL)
	}
	if key != nil {
		return newDecryptSource(seg, key, iv)
	}
	if a.kind == "dash" && a.unindexed && off <= 0 && end <= 0 {
		return &fileSource{segmentSource: seg, a: a}, nil
	}
	return seg, nil
}

// memSource is a manifest, held in memory.
type memSource struct{ *bytes.Reader }

func (m *memSource) Size() int64 { return m.Reader.Size() }

// resolve is ref against base, as a mapped path when it is HTTP(S).
func resolve(base, ref string) string {
	if strings.HasPrefix(ref, "data:") || strings.HasPrefix(ref, mapPrefix) {
		return ref
	}
	if hasScheme(ref) {
		return mapURL(ref)
	}
	return mapURL(resolveURL(base, ref))
}

func hasScheme(ref string) bool {
	if len(ref) < 7 {
		return false
	}
	return strings.EqualFold(ref[:7], "http://") || (len(ref) >= 8 && strings.EqualFold(ref[:8], "https://"))
}

// isSimpleRelPath reports whether ref is a plain relative segment filename
// (e.g. "seg_00001.ts") whose RFC 3986 resolution against a clean base dir is
// simply baseDir + ref without url.Parse/ResolveReference overhead.
func isSimpleRelPathBytes(ref []byte) bool {
	if len(ref) == 0 || (len(ref) == 1 && ref[0] == '.') || (len(ref) == 2 && ref[0] == '.' && ref[1] == '.') {
		return false
	}
	for _, c := range ref {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func isSimpleRelPath(ref string) bool {
	if len(ref) == 0 || ref == "." || ref == ".." {
		return false
	}
	for i := range len(ref) {
		c := ref[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// mappedBaseDir returns the mapped directory prefix (e.g.
// "/nsgo-media/https/host/a/b/") when baseURL is a clean http(s) URL without
// userinfo, opaque parts, or dot segments; empty otherwise.
func mappedBaseDir(baseURL *url.URL) string {
	if baseURL == nil || baseURL.Opaque != "" || baseURL.User != nil || baseURL.Host == "" {
		return ""
	}
	scheme := strings.ToLower(baseURL.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	p := baseURL.EscapedPath()
	if strings.Contains(p, "/.") {
		return ""
	}
	dir := "/"
	if slash := strings.LastIndexByte(p, '/'); slash >= 0 {
		dir = p[:slash+1]
	}
	return mapPrefix + scheme + "/" + baseURL.Host + dir
}

func resolveWithBase(baseURL *url.URL, base, mappedDir, ref string) string {
	if strings.HasPrefix(ref, "data:") || strings.HasPrefix(ref, mapPrefix) {
		return ref
	}
	if hasScheme(ref) {
		return mapURL(ref)
	}
	if mappedDir != "" && isSimpleRelPath(ref) {
		return mappedDir + ref
	}
	if baseURL != nil {
		if r, err := parseURL(ref); err == nil {
			return mapURL(baseURL.ResolveReference(r).String())
		}
		return mapURL(ref)
	}
	return mapURL(resolveURL(base, ref))
}

// rewriteHLS maps every URI of an HLS playlist, its lines and its tags'
// URI attributes, resolved against from. live reports a media playlist
// with no end.
func rewriteHLS(data []byte, from string) (out []byte, live bool) {
	baseURL, _ := parseURL(from)
	mappedDir := mappedBaseDir(baseURL)
	var b bytes.Buffer
	b.Grow(len(data) + len(data)/2)
	media, ended := false, false
	for rest := data; len(rest) > 0; {
		var line []byte
		if nl := bytes.IndexByte(rest, '\n'); nl >= 0 {
			line, rest = rest[:nl+1], rest[nl+1:]
		} else {
			line, rest = rest, nil
		}
		body := bytes.TrimRight(line, "\r\n")
		eol := line[len(body):]
		t := bytes.TrimSpace(body)
		switch {
		case len(t) == 0:
			b.Write(body)
		case t[0] == '#':
			if bytes.HasPrefix(t, []byte("#EXTINF")) {
				media = true
			} else if bytes.HasPrefix(t, []byte("#EXT-X-ENDLIST")) {
				ended = true
			}
			if bytes.Contains(body, []byte(`URI="`)) {
				b.WriteString(rewriteURIAttrWithBase(string(body), baseURL, from, mappedDir))
			} else {
				b.Write(body)
			}
		default:
			if mappedDir != "" && isSimpleRelPathBytes(t) {
				b.WriteString(mappedDir)
				b.Write(t)
			} else {
				b.WriteString(resolveWithBase(baseURL, from, mappedDir, string(t)))
			}
		}
		b.Write(eol)
	}
	return b.Bytes(), media && !ended
}

// rewriteURIAttr maps a tag's URI="..." attribute.
func rewriteURIAttrWithBase(tag string, baseURL *url.URL, from, mappedDir string) string {
	i := strings.Index(tag, `URI="`)
	if i < 0 {
		return tag
	}
	start := i + len(`URI="`)
	n := strings.IndexByte(tag[start:], '"')
	if n < 0 {
		return tag
	}
	return tag[:start] + resolveWithBase(baseURL, from, mappedDir, tag[start:start+n]) + tag[start+n:]
}

// bandwidth estimates the network's rate from the segments downloaded.
type bandwidth struct {
	mu      sync.Mutex
	bps     float64
	samples int
}

// add takes a segment of n bytes that took d to arrive.
func (b *bandwidth) add(n int64, d time.Duration) {
	if n < 16<<10 || d <= 0 {
		return // too small to tell the rate from the latency
	}
	rate := float64(n*8) / d.Seconds()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.samples == 0 {
		b.bps = rate
	} else {
		b.bps = 0.7*b.bps + 0.3*rate
	}
	b.samples++
}

// estimate is the rate in bits per second, 0 before a sample.
func (b *bandwidth) estimate() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bps
}

var segmentChunkPool = sync.Pool{
	New: func() any {
		b := make([]byte, 64<<10)
		return &b
	},
}

type segChunk struct {
	ptr  *[]byte
	data []byte
}

// segmentSource downloads one resource of an adaptive stream ahead of the
// demuxer, into at most maxSegmentBuffer bytes, timing the download while
// it is not waiting for room.
type segmentSource struct {
	url         string
	finalURL    string
	contentType string
	size        int64 // the whole resource's, -1 when unknown
	ranged      bool  // the server sent the range asked for
	bw          *bandwidth
	cancel      context.CancelFunc
	done        chan struct{}

	mu        sync.Mutex
	cond      *sync.Cond
	buf       []byte // optional inline buffer (used by test fixtures)
	bufOff    int
	chunks    []segChunk // ring of downloaded pooled chunks
	chunkHead int
	chunkCnt  int
	headOff   int // read offset in chunks[chunkHead].data
	avail     int // unread bytes across chunks
	pos       int64
	off       int64 // where the download started
	err       error // io.EOF once the download ended
	shut      bool
}

func (s *segmentSource) availLocked() int {
	return (len(s.buf) - s.bufOff) + s.avail
}

func (s *segmentSource) pushChunkLocked(c segChunk) {
	if len(s.chunks) == 0 {
		s.chunks = make([]segChunk, 32)
	} else if s.chunkCnt == len(s.chunks) {
		old := s.chunks
		n := len(old)
		next := make([]segChunk, n*2)
		first := min(s.chunkCnt, n-s.chunkHead)
		copy(next, old[s.chunkHead:s.chunkHead+first])
		if first < s.chunkCnt {
			copy(next[first:], old[:s.chunkCnt-first])
		}
		s.chunks = next
		s.chunkHead = 0
	}
	mask := len(s.chunks) - 1
	s.chunks[(s.chunkHead+s.chunkCnt)&mask] = c
	s.chunkCnt++
	s.avail += len(c.data)
}

func (s *segmentSource) popChunkLocked() *[]byte {
	c := &s.chunks[s.chunkHead]
	ptr := c.ptr
	*c = segChunk{}
	s.chunkHead = (s.chunkHead + 1) & (len(s.chunks) - 1)
	s.chunkCnt--
	s.headOff = 0
	return ptr
}

func (s *segmentSource) clearChunksLocked() {
	if len(s.chunks) > 0 {
		mask := len(s.chunks) - 1
		for i := range s.chunkCnt {
			idx := (s.chunkHead + i) & mask
			if ptr := s.chunks[idx].ptr; ptr != nil {
				segmentChunkPool.Put(ptr)
			}
			s.chunks[idx] = segChunk{}
		}
	}
	s.chunkHead, s.chunkCnt, s.headOff, s.avail = 0, 0, 0, 0
}

// newSegmentSource starts a GET of url from off, up to end when above 0,
// and returns once the response's headers arrived.
func newSegmentSource(ctx context.Context, client *http.Client, url string, header http.Header, off, end int64, bw *bandwidth) (*segmentSource, error) {
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	if h := header.Get("Host"); h != "" {
		req.Host = h
	}
	if end > off {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, end-1))
	} else if off > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", off))
	}
	started := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	s := &segmentSource{url: url, finalURL: resp.Request.URL.String(), contentType: resp.Header.Get("Content-Type"),
		size: -1, bw: bw, cancel: cancel, done: make(chan struct{}), pos: off, off: off}
	s.cond = sync.NewCond(&s.mu)
	switch resp.StatusCode {
	case http.StatusPartialContent:
		s.ranged = true
		if cr := resp.Header.Get("Content-Range"); cr != "" {
			if i := strings.LastIndexByte(cr, '/'); i >= 0 {
				s.size, _ = strconv.ParseInt(cr[i+1:], 10, 64)
			}
		}
	case http.StatusOK:
		s.size = resp.ContentLength
		if off > 0 {
			// The server sent the whole resource: skip to the range.
			if _, err := io.CopyN(io.Discard, resp.Body, off); err != nil {
				resp.Body.Close()
				cancel()
				return nil, err
			}
		}
	default:
		resp.Body.Close()
		cancel()
		return nil, fmt.Errorf("http: %s: %s", url, resp.Status)
	}
	if s.size <= 0 {
		s.size = -1
	}
	limit := int64(-1)
	if end > off {
		limit = end - off
	}
	go s.download(resp.Body, limit, started)
	return s, nil
}

// download reads the body into the buffer. The bandwidth is sampled from
// the request on, every sampleBytes and at the end, so a long byte range
// counts as it arrives, until the download first waits for room: what
// arrives after that the system had buffered meanwhile.
func (s *segmentSource) download(body io.ReadCloser, limit int64, started time.Time) {
	defer close(s.done)
	defer body.Close()
	var r io.Reader = body
	if limit >= 0 {
		r = io.LimitReader(body, limit)
	}
	var n int64 // bytes since the last sample
	waited := false
	sample := func(now time.Time) {
		if !waited {
			s.bw.add(n, now.Sub(started))
		}
		n, started = 0, now
	}
	for {
		chunkPtr := segmentChunkPool.Get().(*[]byte)
		chunk := *chunkPtr
		k, err := r.Read(chunk)
		s.mu.Lock()
		if k > 0 && !s.shut {
			s.pushChunkLocked(segChunk{ptr: chunkPtr, data: chunk[:k]})
			n += int64(k)
			s.cond.Broadcast()
		} else {
			segmentChunkPool.Put(chunkPtr)
		}
		avail := s.availLocked()
		if err == nil && (n >= sampleBytes || avail >= maxSegmentBuffer) {
			sample(time.Now())
		}
		if err == nil && avail >= maxSegmentBuffer {
			for s.availLocked() >= maxSegmentBuffer && !s.shut {
				s.cond.Wait()
			}
			waited = true
		}
		if err == nil && s.shut {
			err = context.Canceled
		}
		if err != nil {
			s.err = err
			s.cond.Broadcast()
			s.mu.Unlock()
			if errors.Is(err, io.EOF) {
				sample(time.Now())
			}
			return
		}
		s.mu.Unlock()
	}
}

func (s *segmentSource) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.availLocked() == 0 && s.err == nil && !s.shut {
		s.cond.Wait()
	}
	if s.availLocked() == 0 {
		if s.shut {
			return 0, context.Canceled
		}
		return 0, s.err
	}
	total := 0
	if s.bufOff < len(s.buf) {
		n := copy(p, s.buf[s.bufOff:])
		s.bufOff += n
		if s.bufOff == len(s.buf) {
			s.buf = s.buf[:0]
			s.bufOff = 0
		}
		total += n
	}
	for total < len(p) && s.chunkCnt > 0 {
		c := &s.chunks[s.chunkHead]
		n := copy(p[total:], c.data[s.headOff:])
		s.headOff += n
		s.avail -= n
		total += n
		if s.headOff == len(c.data) {
			if ptr := s.popChunkLocked(); ptr != nil {
				segmentChunkPool.Put(ptr)
			}
		}
	}
	s.pos += int64(total)
	s.cond.Broadcast()
	return total, nil
}

// Seek only tells the position or skips forward over what downloaded:
// demuxers read segments through.
func (s *segmentSource) Seek(off int64, whence int) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch whence {
	case io.SeekCurrent:
		off += s.pos
	case io.SeekEnd:
		if s.size < 0 {
			return 0, errors.New("http: unknown size")
		}
		off += s.size
	}
	if off == s.pos {
		return off, nil
	}
	if d := off - s.pos; d > 0 && d <= int64(s.availLocked()) {
		rem := int(d)
		if bufAvail := len(s.buf) - s.bufOff; bufAvail > 0 {
			skip := min(rem, bufAvail)
			s.bufOff += skip
			if s.bufOff == len(s.buf) {
				s.buf = s.buf[:0]
				s.bufOff = 0
			}
			rem -= skip
		}
		for rem > 0 && s.chunkCnt > 0 {
			c := &s.chunks[s.chunkHead]
			chunkAvail := len(c.data) - s.headOff
			if rem < chunkAvail {
				s.headOff += rem
				s.avail -= rem
				rem = 0
			} else {
				rem -= chunkAvail
				s.avail -= chunkAvail
				if ptr := s.popChunkLocked(); ptr != nil {
					segmentChunkPool.Put(ptr)
				}
			}
		}
		s.pos = off
		s.cond.Broadcast()
		return off, nil
	}
	return 0, errors.New("http: a segment seeks only forward")
}

func (s *segmentSource) Size() int64 { return s.size }

// Start is where the byte range the source reads starts.
func (s *segmentSource) Start() int64 { return s.off }

// Close stops the download and waits for it.
func (s *segmentSource) Close() error {
	s.mu.Lock()
	s.shut = true
	s.buf = nil
	s.bufOff = 0
	s.clearChunksLocked()
	s.cond.Broadcast()
	s.mu.Unlock()
	s.cancel()
	<-s.done
	return nil
}

const decryptBufSize = (64 << 10) + 32

var decryptBufPool = sync.Pool{
	New: func() any {
		return new([decryptBufSize]byte)
	},
}

// decryptSource decrypts an AES-128 segment: CBC over the whole resource
// with PKCS#7 padding, as HLS encrypts it.
type decryptSource struct {
	src     *segmentSource
	mode    cipher.BlockMode
	bufPtr  *[decryptBufSize]byte // pooled single buffer: [0:16]=held, [16:]=ciphertext/plaintext
	outOff  int                   // unread plaintext start in bufPtr
	outEnd  int                   // unread plaintext end in bufPtr
	held    [aes.BlockSize]byte   // the last block decrypted, kept until the padding shows
	hasHeld bool
	tail    [aes.BlockSize]byte // unaligned ciphertext (<16 bytes) awaiting next read
	tailLen int
	pos     int64
	srcEOF  bool
}

func newDecryptSource(src *segmentSource, key, iv []byte) (*decryptSource, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		src.Close()
		return nil, err
	}
	return &decryptSource{src: src, mode: cipher.NewCBCDecrypter(block, iv)}, nil
}

func (d *decryptSource) releaseBuf() {
	if d.bufPtr != nil {
		decryptBufPool.Put(d.bufPtr)
		d.bufPtr = nil
	}
}

func (d *decryptSource) Read(p []byte) (int, error) {
	for d.outOff >= d.outEnd {
		if d.srcEOF {
			d.releaseBuf()
			return 0, io.EOF
		}
		if d.bufPtr == nil {
			d.bufPtr = decryptBufPool.Get().(*[decryptBufSize]byte)
		}
		buf := d.bufPtr[:]
		if d.tailLen > 0 {
			copy(buf[aes.BlockSize:aes.BlockSize+d.tailLen], d.tail[:d.tailLen])
		}
		n, err := d.src.Read(buf[aes.BlockSize+d.tailLen:])
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		inLen := d.tailLen + n
		whole := inLen &^ (aes.BlockSize - 1)
		rem := inLen - whole
		outStart, outEnd := aes.BlockSize, aes.BlockSize
		if whole > 0 {
			// CBC decryption supports decrypting in place (dst == src).
			d.mode.CryptBlocks(buf[aes.BlockSize:aes.BlockSize+whole], buf[aes.BlockSize:aes.BlockSize+whole])
			if d.hasHeld {
				copy(buf[:aes.BlockSize], d.held[:])
				outStart = 0
			}
			outEnd = whole
			copy(d.held[:], buf[whole:whole+aes.BlockSize])
			d.hasHeld = true
			if rem > 0 {
				copy(d.tail[:rem], buf[aes.BlockSize+whole:aes.BlockSize+inLen])
			}
			d.tailLen = rem
		} else if n > 0 {
			copy(d.tail[d.tailLen:inLen], buf[aes.BlockSize+d.tailLen:aes.BlockSize+inLen])
			d.tailLen = inLen
		}
		if errors.Is(err, io.EOF) {
			d.srcEOF = true
			if d.tailLen != 0 {
				d.releaseBuf()
				return 0, errors.New("hls: an AES-128 segment is not whole blocks")
			}
			if d.hasHeld {
				pad := int(d.held[aes.BlockSize-1])
				if pad == 0 || pad > aes.BlockSize {
					d.releaseBuf()
					return 0, errors.New("hls: bad AES-128 padding")
				}
				unpadded := aes.BlockSize - pad
				d.hasHeld = false
				if unpadded > 0 {
					if whole > 0 {
						// buf[outEnd : outEnd+aes.BlockSize] already holds the last decrypted block.
						outEnd += unpadded
					} else {
						copy(buf[:unpadded], d.held[:unpadded])
						outStart, outEnd = 0, unpadded
					}
				}
			}
		}
		d.outOff, d.outEnd = outStart, outEnd
	}
	n := copy(p, d.bufPtr[d.outOff:d.outEnd])
	d.outOff += n
	d.pos += int64(n)
	if d.srcEOF && d.outOff >= d.outEnd {
		d.releaseBuf()
	}
	return n, nil
}

// Seek only tells the position: decryption runs from the start.
func (d *decryptSource) Seek(off int64, whence int) (int64, error) {
	if whence == io.SeekCurrent {
		off += d.pos
	}
	if whence != io.SeekEnd && off == d.pos {
		return off, nil
	}
	return 0, errors.New("hls: an encrypted segment does not seek")
}

func (d *decryptSource) Size() int64 { return -1 }

func (d *decryptSource) Close() error {
	d.releaseBuf()
	return d.src.Close()
}

func isXMLSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func xmlLocalName(name []byte) []byte {
	if i := bytes.IndexByte(name, ':'); i >= 0 {
		return name[i+1:]
	}
	return name
}

func containsFoldASCIIBytes(b []byte, sub string) bool {
	n := len(sub)
	if n == 0 {
		return true
	}
	if len(b) < n {
		return false
	}
	first := sub[0]
	for i := 0; i <= len(b)-n; i++ {
		c := b[i]
		if c == first || (c >= 'A' && c <= 'Z' && c+'a'-'A' == first) {
			match := true
			for j := 1; j < n; j++ {
				cb := b[i+j]
				if cb >= 'A' && cb <= 'Z' {
					cb += 'a' - 'A'
				}
				if cb != sub[j] {
					match = false
					break
				}
			}
			if match {
				return true
			}
		}
	}
	return false
}

func xmlEscapeToString(s string) string {
	if !strings.ContainsAny(s, "&<>'\"\t\n\r") {
		return s
	}
	var esc strings.Builder
	esc.Grow(len(s) + 16)
	xml.EscapeText(&esc, []byte(s))
	return esc.String()
}

// rewriteDASH maps a DASH manifest's references: each BaseURL resolved
// against the ones above it and from becomes a mapped absolute path, and
// absolute or root-relative templates and Locations become mapped too.
// Relative templates are left for the demuxer to resolve against the
// mapped BaseURLs. live reports a dynamic manifest, and files are the
// representations that are single files.
func rewriteDASH(data []byte, from string) (out []byte, live bool, files []dashFile, err error) {
	type edit struct {
		start, end int64
		text       string
	}
	var edits []edit
	// bases[i] is the base URL of the i-th open element's children.
	bases := make([]string, 1, 8)
	bases[0] = from
	// open is what the open elements say of their representations.
	open := make([]dashElement, 1, 8)
	text := "" // the element whose text is being read: BaseURL or Location
	var textStart int64 = -1

	n := len(data)
	for pos := 0; pos < n; {
		lt := bytes.IndexByte(data[pos:], '<')
		if lt < 0 {
			break
		}
		tagStart := pos + lt
		i := tagStart + 1
		if i >= n {
			return nil, false, nil, errors.New("dash: unexpected EOF in XML")
		}
		switch data[i] {
		case '?':
			end := bytes.Index(data[i+1:], []byte("?>"))
			if end < 0 {
				return nil, false, nil, errors.New("dash: unclosed processing instruction")
			}
			pos = i + 1 + end + 2
			continue
		case '!':
			rest := data[i+1:]
			switch {
			case bytes.HasPrefix(rest, []byte("--")):
				end := bytes.Index(rest[2:], []byte("-->"))
				if end < 0 {
					return nil, false, nil, errors.New("dash: unclosed comment")
				}
				pos = i + 1 + 2 + end + 3
			case bytes.HasPrefix(rest, []byte("[CDATA[")):
				end := bytes.Index(rest[7:], []byte("]]>"))
				if end < 0 {
					return nil, false, nil, errors.New("dash: unclosed CDATA")
				}
				pos = i + 1 + 7 + end + 3
			default:
				// DOCTYPE or other declaration.
				depth := 0
				j := i + 1
				for j < n {
					c := data[j]
					if c == '"' || c == '\'' {
						q := c
						j++
						for j < n && data[j] != q {
							j++
						}
						if j >= n {
							return nil, false, nil, errors.New("dash: unclosed quote in declaration")
						}
					} else if c == '[' {
						depth++
					} else if c == ']' && depth > 0 {
						depth--
					} else if c == '>' && depth == 0 {
						break
					}
					j++
				}
				if j >= n {
					return nil, false, nil, errors.New("dash: unclosed declaration")
				}
				pos = j + 1
			}
			continue
		case '/':
			// End element.
			nameStart := i + 1
			j := nameStart
			for j < n && !isXMLSpace(data[j]) && data[j] != '>' {
				j++
			}
			nameEnd := j
			for j < n && data[j] != '>' {
				j++
			}
			if j >= n {
				return nil, false, nil, errors.New("dash: unclosed end tag")
			}
			pos = j + 1
			if len(bases) <= 1 {
				return nil, false, nil, errors.New("dash: unexpected end element")
			}
			local := xmlLocalName(data[nameStart:nameEnd])
			if textStart >= 0 && string(local) == text {
				raw := strings.TrimSpace(string(data[textStart:tagStart]))
				ref := html.UnescapeString(raw)
				var abs string
				if text == "BaseURL" {
					// A BaseURL sets the base of its parent's other children.
					abs = resolveURL(bases[len(bases)-2], ref)
					bases[len(bases)-2] = abs
					if parent := &open[len(open)-2]; parent.url == "" {
						parent.url = abs
					}
				} else {
					abs = resolveURL(from, ref)
				}
				edits = append(edits, edit{textStart, int64(tagStart), xmlEscapeToString(mapURL(abs))})
				text, textStart = "", -1
			}
			if e := open[len(open)-1]; string(local) == "Representation" && !e.segmented && e.kind != "" && e.url != "" {
				files = append(files, dashFile{at: int64(tagStart), url: e.url, kind: e.kind, indexEnd: e.index})
			}
			bases = bases[:len(bases)-1]
			open = open[:len(open)-1]
			continue
		}

		// Start element or self-closing element.
		nameStart := i
		for i < n && !isXMLSpace(data[i]) && data[i] != '>' && data[i] != '/' {
			i++
		}
		nameEnd := i
		local := xmlLocalName(data[nameStart:nameEnd])

		// Fast path for SegmentTimeline's <S t="..." d="..."/> entries.
		if len(local) == 1 && local[0] == 'S' {
			j := nameEnd
			for j < n && data[j] != '>' {
				if data[j] == '"' || data[j] == '\'' {
					q := data[j]
					j++
					for j < n && data[j] != q {
						j++
					}
					if j >= n {
						return nil, false, nil, errors.New("dash: unclosed attribute quote")
					}
				}
				j++
			}
			if j >= n {
				return nil, false, nil, errors.New("dash: unclosed start tag")
			}
			if data[j-1] == '/' {
				pos = j + 1
				continue
			}
		}

		// Scan the tag's attributes and find its closing '>'.
		base := bases[len(bases)-1]
		child := open[len(open)-1]
		child.url = ""
		isMPD := string(local) == "MPD"
		var tagBuf []byte
		tagCopied := tagStart
		j := nameEnd
		for j < n {
			for j < n && isXMLSpace(data[j]) {
				j++
			}
			if j >= n {
				return nil, false, nil, errors.New("dash: unclosed start tag")
			}
			if data[j] == '>' || data[j] == '/' {
				break
			}
			attrStart := j
			for j < n && !isXMLSpace(data[j]) && data[j] != '=' && data[j] != '>' && data[j] != '/' {
				j++
			}
			attrLocal := xmlLocalName(data[attrStart:j])
			for j < n && isXMLSpace(data[j]) {
				j++
			}
			if j >= n || data[j] != '=' {
				continue
			}
			j++ // skip '='
			for j < n && isXMLSpace(data[j]) {
				j++
			}
			if j >= n || (data[j] != '"' && data[j] != '\'') {
				return nil, false, nil, errors.New("dash: malformed attribute value")
			}
			q := data[j]
			valStart := j + 1
			j = valStart
			for j < n && data[j] != q {
				j++
			}
			if j >= n {
				return nil, false, nil, errors.New("dash: unclosed attribute quote")
			}
			valEnd := j
			val := data[valStart:valEnd]
			j++ // skip closing quote

			switch string(attrLocal) {
			case "type":
				if isMPD && string(val) == "dynamic" {
					live = true
				}
			case "contentType", "mimeType":
				switch {
				case containsFoldASCIIBytes(val, "video"):
					child.kind = "video"
				case containsFoldASCIIBytes(val, "audio"):
					child.kind = "audio"
				case containsFoldASCIIBytes(val, "text"):
					child.kind = "text"
				}
			case "indexRange":
				if dash := bytes.IndexByte(val, '-'); dash >= 0 {
					if idx, perr := strconv.ParseInt(strings.TrimSpace(string(val[dash+1:])), 10, 64); perr == nil && idx > 0 {
						child.index = idx + 1
					}
				}
			case "media", "initialization", "index", "sourceURL":
				if len(val) > 0 && (val[0] == '/' || val[0] == 'h' || val[0] == 'H') {
					rawVal := string(val)
					if mapped := mapRawRef(base, rawVal); mapped != rawVal {
						tagBuf = append(tagBuf, data[tagCopied:valStart]...)
						tagBuf = append(tagBuf, mapped...)
						tagCopied = valEnd
					}
				}
			}
		}
		selfClosing := false
		if j < n && data[j] == '/' {
			selfClosing = true
			j++
		}
		if j >= n || data[j] != '>' {
			return nil, false, nil, errors.New("dash: unclosed start tag")
		}
		tagEnd := j + 1
		pos = tagEnd

		if tagBuf != nil {
			tagBuf = append(tagBuf, data[tagCopied:tagEnd]...)
			edits = append(edits, edit{int64(tagStart), int64(tagEnd), string(tagBuf)})
		}

		if selfClosing {
			switch string(local) {
			case "SegmentTemplate", "SegmentList":
				open[len(open)-1].segmented = true
			case "SegmentBase":
				open[len(open)-1].index = child.index
			case "BaseURL":
				abs := resolveURL(bases[len(bases)-1], "")
				bases[len(bases)-1] = abs
				if parent := &open[len(open)-1]; parent.url == "" {
					parent.url = abs
				}
			}
			continue
		}

		switch string(local) {
		case "BaseURL", "Location":
			text, textStart = string(local), int64(tagEnd)
		case "SegmentTemplate", "SegmentList":
			open[len(open)-1].segmented = true
		case "SegmentBase":
			open[len(open)-1].index = child.index
		}
		bases = append(bases, base)
		open = append(open, child)
	}
	if len(bases) != 1 {
		return nil, false, nil, errors.New("dash: unexpected EOF")
	}

	var b bytes.Buffer
	b.Grow(len(data) + 256)
	var at int64
	moved := files // whose offsets are still data's
	for _, e := range edits {
		for len(moved) > 0 && moved[0].at < e.end {
			moved[0].at += int64(b.Len()) - at
			moved = moved[1:]
		}
		b.Write(data[at:e.start])
		b.WriteString(e.text)
		at = e.end
	}
	for i := range moved {
		moved[i].at += int64(b.Len()) - at
	}
	b.Write(data[at:])
	return b.Bytes(), live, files, nil
}

// dashElement is what an element of a DASH manifest and those around it
// say of the representations within.
type dashElement struct {
	segmented bool   // a SegmentTemplate or SegmentList names the segments
	index     int64  // the end of SegmentBase's indexRange, 0 for none
	kind      string // "video", "audio" or "text", as the demuxer tells
	url       string // the element's own first BaseURL
}

// mapRawRef maps an attribute's raw value when it is absolute or
// root-relative, keeping templates and entities as they are.
func mapRawRef(base, raw string) string {
	switch {
	case hasScheme(raw):
		return mapURL(raw)
	case strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//"):
		if b, err := parseURL(base); err == nil {
			return mapURL(b.Scheme + "://" + b.Host + raw)
		}
	}
	return raw
}

// resolveURL is ref against base, as a URL.
func resolveURL(base, ref string) string {
	b, err := parseURL(base)
	if err != nil {
		return ref
	}
	r, err := parseURL(ref)
	if err != nil {
		return ref
	}
	return b.ResolveReference(r).String()
}

func parseURL(s string) (*url.URL, error) { return url.Parse(s) }
