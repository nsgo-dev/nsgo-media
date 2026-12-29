package pipeline

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/tdewolff/parse/v2"
	thtml "github.com/tdewolff/parse/v2/html"
)

// Cue is a subtitle shown from Start to End: a text, or the pictures of
// a bitmap track on a canvas of Canvas's size.
type Cue struct {
	// End is openEnd while a bitmap cue's end is not read: it shows until
	// the next cue of its track.
	Start, End time.Duration
	// Gen is the generation it was decoded in, 0 for a file's.
	Gen     uint64
	Text    string
	Canvas  image.Point
	Bitmaps []Bitmap
	// sure is an end the cue gave or the next cue read after it set;
	// otherwise End is only the latest it may end, as DVB's time-out.
	sure bool
}

// Bitmap is a picture of a cue at X, Y on its canvas.
type Bitmap struct {
	X, Y  int
	Image *image.RGBA
}

const openEnd = time.Duration(math.MaxInt64)

// Bounds of the bitmap cues kept: those of the chosen track within
// bitmapWindow of the position, at most bitmapBytes of pictures.
const (
	bitmapWindow = 30 * time.Second
	bitmapBytes  = 64 << 20
)

// cueStore keeps each subtitle track's cues in start order, as they are
// demuxed or parsed; the same cue met again after a seek is kept once.
//
// A bitmap track's cue replaces the one before it, and may come with no
// end, as PGS' do. Such a cue shows only within the span the main input
// has read without a break since it, where no other cue came; a seek
// beyond the span leaves it unshown until it is read again.
type cueTrack struct {
	cues   []Cue
	maxDur time.Duration // longest cue duration, openEnd if any cue has openEnd
	bitmap bool
	file   *bitmapFile
	bytes  int // bitmap track's pictures
}

type cueStore struct {
	hasBitmap atomic.Bool // true once any embedded bitmap subtitle track is registered
	mu        sync.Mutex
	tracks    map[int]*cueTrack
	spanGen   uint64 // the generation the span was last read in
	spanOK    bool
	from      time.Duration
	to        time.Duration // openEnd once the input ended
}

func (s *cueStore) trackLocked(track int) *cueTrack {
	if s.tracks == nil {
		s.tracks = map[int]*cueTrack{}
	}
	tr := s.tracks[track]
	if tr == nil {
		tr = &cueTrack{}
		s.tracks[track] = tr
	}
	return tr
}

func (tr *cueTrack) recordDur(c Cue) {
	dur := openEnd
	if c.End != openEnd {
		dur = c.End - c.Start
	}
	if dur > tr.maxDur {
		tr.maxDur = dur
	}
}

func (s *cueStore) setBitmap(track int) {
	s.mu.Lock()
	s.trackLocked(track).bitmap = true
	s.hasBitmap.Store(true)
	s.mu.Unlock()
}

// read records the main input reading a packet at t in generation gen.
// A read starting within the span goes on with it.
func (s *cueStore) read(gen uint64, t time.Duration) {
	if !s.hasBitmap.Load() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen != s.spanGen || !s.spanOK {
		s.spanGen = gen
		if !s.spanOK || t < s.from || t > s.to {
			s.spanOK, s.from, s.to = true, t, t
		}
	}
	s.to = max(s.to, t)
}

// ended records the main input reaching its end in generation gen.
func (s *cueStore) ended(gen uint64) {
	if !s.hasBitmap.Load() {
		return
	}
	s.mu.Lock()
	if gen == s.spanGen && s.spanOK {
		s.to = openEnd
	}
	s.mu.Unlock()
}

func (s *cueStore) inSpan(start, t time.Duration) bool {
	return s.spanOK && s.from <= start && t <= s.to
}

func (s *cueStore) add(track int, c Cue) {
	if c.Text == "" || c.End <= c.Start {
		return
	}
	c.sure = true
	s.mu.Lock()
	defer s.mu.Unlock()
	tr := s.trackLocked(track)
	cues := tr.cues
	i, _ := slices.BinarySearchFunc(cues, c.Start, func(a Cue, t time.Duration) int { return compareDur(a.Start, t) })
	for j := i; j < len(cues) && cues[j].Start == c.Start; j++ {
		if cues[j].Text == c.Text {
			return
		}
	}
	tr.cues = slices.Insert(cues, i, c)
	tr.recordDur(c)
}

// addBitmap adds a bitmap track's cue, just read, which ends the cues
// before it; one with no bitmaps only ends them.
func (s *cueStore) addBitmap(track int, c Cue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tr := s.trackLocked(track)
	cues := tr.cues
	for j := range cues {
		p := &cues[j]
		if p.Start < c.Start && c.Start < p.End && s.inSpan(p.Start, c.Start) {
			p.End, p.sure = c.Start, true
		}
	}
	if len(c.Bitmaps) == 0 || c.End <= c.Start {
		return
	}
	i, found := slices.BinarySearchFunc(cues, c.Start, func(a Cue, t time.Duration) int { return compareDur(a.Start, t) })
	if found {
		return // read again after a seek
	}
	if i < len(cues) && cues[i].Start < c.End {
		c.End, c.sure = cues[i].Start, true
	}
	tr.cues = slices.Insert(cues, i, c)
	tr.recordDur(c)
	tr.bytes += c.size()
}

func (c *Cue) size() int {
	n := 0
	for _, b := range c.Bitmaps {
		n += len(b.Image.Pix)
	}
	return n
}

// choose forgets the bitmap cues of the track chosen before, and the
// span read while the newly chosen one was not decoding.
func (s *cueStore) choose(old int) {
	s.mu.Lock()
	if tr := s.tracks[old]; tr != nil && tr.bitmap {
		tr.cues = nil
		tr.maxDur = 0
		tr.bytes = 0
	}
	s.spanOK = false
	s.mu.Unlock()
}

func (s *cueStore) set(track int, cues []Cue) {
	slices.SortStableFunc(cues, func(a, b Cue) int { return compareDur(a.Start, b.Start) })
	var md time.Duration
	for i := range cues {
		cues[i].sure = true
		dur := openEnd
		if cues[i].End != openEnd {
			dur = cues[i].End - cues[i].Start
		}
		if dur > md {
			md = dur
		}
	}
	s.mu.Lock()
	tr := s.trackLocked(track)
	tr.cues = cues
	tr.maxDur = md
	s.mu.Unlock()
}

func (s *cueStore) setFile(track int, f *bitmapFile) {
	s.mu.Lock()
	s.trackLocked(track).file = f
	s.mu.Unlock()
}

// at returns the track's cues showing at t, a bitmap file's turned by
// rot. It forgets a bitmap track's cues far from t.
func (s *cueStore) at(track int, t time.Duration, rot int) []Cue {
	return s.atInto(track, t, rot, nil)
}

// atInto is at appending into dst[:0].
func (s *cueStore) atInto(track int, t time.Duration, rot int, dst []Cue) []Cue {
	out := dst[:0]
	s.mu.Lock()
	tr := s.tracks[track]
	if tr == nil {
		s.mu.Unlock()
		return out
	}
	if tr.file != nil {
		if c, ok := tr.file.at(t, rot); ok {
			out = append(out, c)
		}
		s.mu.Unlock()
		return out
	}
	if tr.bitmap {
		s.prune(tr, t)
	}
	cues := tr.cues
	start := 0
	if md := tr.maxDur; md > 0 && md < openEnd && t > md {
		target := t - md
		lo, hi := 0, len(cues)
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if cues[mid].Start < target {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		start = lo
	}
	for _, c := range cues[start:] {
		if c.Start > t {
			break
		}
		if t < c.End && (c.sure || s.inSpan(c.Start, t)) {
			out = append(out, c)
		}
	}
	s.mu.Unlock()
	return out
}

// prune drops a bitmap track's cues that ended or start more than
// bitmapWindow from t, then the farthest while they hold too many bytes.
func (s *cueStore) prune(tr *cueTrack, t time.Duration) {
	cues := tr.cues
	far := func(c Cue) time.Duration {
		switch {
		case c.Start > t:
			return c.Start - t
		case c.End <= t:
			return t - c.End
		}
		return 0
	}
	n := tr.bytes
	cues = slices.DeleteFunc(cues, func(c Cue) bool {
		if far(c) > bitmapWindow {
			n -= c.size()
			return true
		}
		return false
	})
	for n > bitmapBytes && len(cues) > 1 {
		i := 0
		if far(cues[len(cues)-1]) > far(cues[0]) {
			i = len(cues) - 1
		}
		n -= cues[i].size()
		cues = slices.Delete(cues, i, i+1)
	}
	tr.cues, tr.bytes = cues, n
}

func (s *cueStore) close() {
	s.mu.Lock()
	for _, tr := range s.tracks {
		if tr.file != nil {
			tr.file.close()
			tr.file = nil
		}
	}
	s.mu.Unlock()
}

func compareDur(a, b time.Duration) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// assText is the text of an ASS event line as FFmpeg's decoders give it,
// "ReadOrder,Layer,Style,Name,MarginL,MarginR,MarginV,Effect,Text", or a
// Dialogue line of a file, with override tags removed.
func assText(line string, fields int) string {
	if fields <= 0 {
		return ""
	}
	s := line
	for range fields - 1 {
		i := strings.IndexByte(s, ',')
		if i < 0 {
			return ""
		}
		s = s[i+1:]
	}
	return plainASS(s)
}

var (
	assReplacer    = strings.NewReplacer(`\N`, "\n", `\n`, "\n", `\h`, " ")
	markupReplacer = strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&nbsp;", " ", "&lrm;", "", "&rlm;", "")
)

// stripASSTags removes `{...}` override blocks, matching `\{[^}]*\}`.
func stripASSTags(s string) string {
	i := strings.IndexByte(s, '{')
	if i < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	pos := 0
	for {
		end := strings.IndexByte(s[i+1:], '}')
		if end < 0 {
			break
		}
		b.WriteString(s[pos:i])
		pos = i + 1 + end + 1
		next := strings.IndexByte(s[pos:], '{')
		if next < 0 {
			break
		}
		i = pos + next
	}
	if pos == 0 {
		return s
	}
	b.WriteString(s[pos:])
	return b.String()
}

type markupScratch struct {
	in  []byte
	out []byte
	rep strings.Builder
}

var markupScratchPool = sync.Pool{
	New: func() any {
		return &markupScratch{
			in:  make([]byte, 0, 256),
			out: make([]byte, 0, 256),
		}
	},
}

// stripHTMLTagsBytes removes HTML tags from s using the HTML5 lexer, appending
// the stripped bytes to dst and reusing *inBuf as the lexer's scratch buffer.
// It reports whether any tag was removed.
func stripHTMLTagsBytes(dst []byte, inBuf *[]byte, s string) ([]byte, bool) {
	if strings.IndexByte(s, '<') < 0 {
		return dst, false
	}
	if cap(*inBuf) <= len(s) {
		*inBuf = make([]byte, len(s), len(s)+1)
	}
	buf := (*inBuf)[:len(s)]
	copy(buf, s)
	in := parse.NewInputBytes(buf)
	l := thtml.NewLexer(in)
	inTag := false
	tagStart := 0
	changed := false
	for {
		tt, raw := l.Next()
		switch tt {
		case thtml.ErrorToken:
			if !changed {
				return dst, false
			}
			if inTag {
				dst = append(dst, s[tagStart:]...)
			}
			return dst, true
		case thtml.StartTagToken:
			tagStart = in.Offset() - len(raw)
			inTag = true
		case thtml.AttributeToken:
		case thtml.StartTagCloseToken, thtml.StartTagVoidToken:
			if inTag {
				if !changed {
					dst = append(dst, s[:tagStart]...)
					changed = true
				}
				inTag = false
			}
		case thtml.EndTagToken:
			tokEnd := in.Offset()
			tokStart := tokEnd - len(raw)
			if len(raw) > 0 && raw[len(raw)-1] == '>' {
				if !changed {
					dst = append(dst, s[:tokStart]...)
					changed = true
				}
			} else if changed {
				dst = append(dst, s[tokStart:tokEnd]...)
			}
		default:
			if changed {
				tokEnd := in.Offset()
				tokStart := tokEnd - len(raw)
				dst = append(dst, s[tokStart:tokEnd]...)
			}
		}
	}
}

func plainASS(s string) string {
	sc := markupScratchPool.Get().(*markupScratch)
	out := plainASSWith(&sc.rep, s)
	sc.rep.Reset()
	markupScratchPool.Put(sc)
	return out
}

func replaceWithBuilder(rep *strings.Replacer, b *strings.Builder, s string) string {
	b.Reset()
	b.Grow(len(s))
	_, _ = rep.WriteString(b, s)
	return b.String()
}

func plainASSWith(b *strings.Builder, s string) string {
	// Skip leading `{...}` override blocks so the common single-prefix case
	// (e.g. `{\an8}Line\Nnext`) avoids scanning for further tags.
	for len(s) > 0 && s[0] == '{' {
		end := strings.IndexByte(s[1:], '}')
		if end < 0 {
			break
		}
		s = s[end+2:]
	}
	i := strings.IndexByte(s, '{')
	hasSlash := strings.IndexByte(s, '\\') >= 0
	if i < 0 {
		if !hasSlash {
			return strings.TrimSpace(s)
		}
		return strings.TrimSpace(replaceWithBuilder(assReplacer, b, s))
	}
	if !hasSlash {
		return strings.TrimSpace(stripASSTags(s))
	}
	b.Reset()
	b.Grow(len(s))
	pos := 0
	for {
		end := strings.IndexByte(s[i+1:], '}')
		if end < 0 {
			break
		}
		if i > pos && s[i-1] == '\\' {
			// Rare edge case: escape backslash split across an override block (e.g. `\{tag}N`).
			return strings.TrimSpace(replaceWithBuilder(assReplacer, b, stripASSTags(s)))
		}
		_, _ = assReplacer.WriteString(b, s[pos:i])
		pos = i + 1 + end + 1
		next := strings.IndexByte(s[pos:], '{')
		if next < 0 {
			break
		}
		i = pos + next
	}
	if pos == 0 {
		return strings.TrimSpace(replaceWithBuilder(assReplacer, b, s))
	}
	_, _ = assReplacer.WriteString(b, s[pos:])
	return strings.TrimSpace(b.String())
}

// plainMarkup drops SRT's and WebVTT's markup, such as <i> and <c.red>.
func plainMarkup(s string) string {
	if strings.IndexByte(s, '<') < 0 && strings.IndexByte(s, '&') < 0 {
		return strings.TrimSpace(s)
	}
	sc := markupScratchPool.Get().(*markupScratch)
	out := plainMarkupScratch(s, &sc.in, &sc.out, &sc.rep)
	sc.rep.Reset()
	markupScratchPool.Put(sc)
	return out
}

func plainMarkupScratch(s string, inBuf, outBuf *[]byte, repBuf *strings.Builder) string {
	if strings.IndexByte(s, '<') >= 0 {
		stripped, changed := stripHTMLTagsBytes((*outBuf)[:0], inBuf, s)
		*outBuf = stripped
		if changed {
			trimmed := bytes.TrimSpace(stripped)
			if bytes.IndexByte(trimmed, '&') < 0 {
				return string(trimmed)
			}
			return strings.TrimSpace(replaceWithBuilder(markupReplacer, repBuf, string(trimmed)))
		}
	}
	if strings.IndexByte(s, '&') >= 0 {
		return strings.TrimSpace(replaceWithBuilder(markupReplacer, repBuf, s))
	}
	return strings.TrimSpace(s)
}

// ParseSubtitleFile reads an SRT, WebVTT or ASS/SSA file into cues, by its
// extension, from UTF-8 or UTF-16 with a byte order mark. VobSub files
// are bitmaps, which AddSubtitles reads instead.
func ParseSubtitleFile(path string) ([]Cue, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := decodeText(data)
	switch strings.ToLower(filepath.Ext(path)) {
	case ".srt":
		return parseSRT(text)
	case ".vtt":
		return parseVTT(text)
	case ".ass", ".ssa":
		return parseASS(text)
	}
	return nil, fmt.Errorf("subtitles: %s is not an SRT, WebVTT or ASS file", filepath.Base(path))
}

func decodeText(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}):
		data = data[3:]
	case bytes.HasPrefix(data, []byte{0xFF, 0xFE}), bytes.HasPrefix(data, []byte{0xFE, 0xFF}):
		big := data[0] == 0xFE
		data = data[2:]
		u := make([]uint16, len(data)/2)
		for i := range u {
			if big {
				u[i] = uint16(data[2*i])<<8 | uint16(data[2*i+1])
			} else {
				u[i] = uint16(data[2*i+1])<<8 | uint16(data[2*i])
			}
		}
		return normalizeNewlines(string(utf16.Decode(u)))
	}
	s := string(data)
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
	}
	return normalizeNewlines(s)
}

func normalizeNewlines(s string) string {
	i := strings.IndexByte(s, '\r')
	if i < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	pos := 0
	for {
		b.WriteString(s[pos:i])
		b.WriteByte('\n')
		if i+1 < len(s) && s[i+1] == '\n' {
			pos = i + 2
		} else {
			pos = i + 1
		}
		next := strings.IndexByte(s[pos:], '\r')
		if next < 0 {
			break
		}
		i = pos + next
	}
	b.WriteString(s[pos:])
	return b.String()
}

const asciiSpaces = " \t\n\f\r"

// parseClockToken validates and parses a subtitle timestamp token of the form
// `(?:\d+:)?\d{1,2}:\d{2}[.,]\d{1,3}` using stdlib strings.Cut and strconv.ParseUint.
// When trailing is true, cue settings may follow the fractional digits.
func parseClockToken(s string, trailing bool) (tok string, dur time.Duration, ok bool) {
	sep := strings.IndexAny(s, ".,")
	if sep <= 0 {
		return "", 0, false
	}
	hms := s[:sep]
	fracRest := s[sep+1:]
	fracLen := 0
	for fracLen < len(fracRest) && fracLen < 3 && fracRest[fracLen] >= '0' && fracRest[fracLen] <= '9' {
		fracLen++
	}
	if fracLen == 0 {
		return "", 0, false
	}
	end := sep + 1 + fracLen
	if !trailing && end != len(s) {
		return "", 0, false
	}
	p1, rest, hasColon := strings.Cut(hms, ":")
	if !hasColon || len(p1) == 0 {
		return "", 0, false
	}
	var hStr, mStr, sStr string
	if p2, p3, hasSecond := strings.Cut(rest, ":"); hasSecond {
		if strings.IndexByte(p3, ':') >= 0 || len(p2) < 1 || len(p2) > 2 || len(p3) != 2 {
			return "", 0, false
		}
		hStr, mStr, sStr = p1, p2, p3
	} else {
		if len(p1) > 2 || len(rest) != 2 {
			return "", 0, false
		}
		mStr, sStr = p1, rest
	}
	var h uint64
	var err error
	if hStr != "" {
		if h, err = strconv.ParseUint(hStr, 10, 64); err != nil {
			return "", 0, false
		}
	}
	m, err := strconv.ParseUint(mStr, 10, 64)
	if err != nil {
		return "", 0, false
	}
	sec, err := strconv.ParseUint(sStr, 10, 64)
	if err != nil {
		return "", 0, false
	}
	frac, err := strconv.ParseUint(fracRest[:fracLen], 10, 64)
	if err != nil {
		return "", 0, false
	}
	tok = s[:end]
	if h > 1<<20 {
		d, perr := parseClockSlow(tok)
		if perr != nil {
			return "", 0, false
		}
		return tok, d, true
	}
	var nanos uint64
	switch fracLen {
	case 1:
		nanos = frac * 100_000_000
	case 2:
		nanos = frac * 10_000_000
	case 3:
		nanos = frac * 1_000_000
	}
	dur = time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(sec)*time.Second + time.Duration(nanos)
	return tok, dur, true
}

// parseTimingLine matches
// `^\s*((?:\d+:)?\d{1,2}:\d{2}[.,]\d{1,3})\s*-->\s*((?:\d+:)?\d{1,2}:\d{2}[.,]\d{1,3})`.
func parseTimingLine(l string) (startStr, endStr string, ok bool) {
	before, after, found := strings.Cut(l, "-->")
	if !found {
		return "", "", false
	}
	t1, _, ok := parseClockToken(strings.Trim(before, asciiSpaces), false)
	if !ok {
		return "", "", false
	}
	t2, _, ok := parseClockToken(strings.TrimLeft(after, asciiSpaces), true)
	if !ok {
		return "", "", false
	}
	return t1, t2, true
}

// parseTimingLineDurations parses SRT/WebVTT timing lines directly to durations.
func parseTimingLineDurations(l string) (start, end time.Duration, ok bool) {
	before, after, found := strings.Cut(l, "-->")
	if !found {
		return 0, 0, false
	}
	_, d1, ok := parseClockToken(strings.Trim(before, asciiSpaces), false)
	if !ok {
		return 0, 0, false
	}
	_, d2, ok := parseClockToken(strings.TrimLeft(after, asciiSpaces), true)
	if !ok {
		return 0, 0, false
	}
	return d1, d2, true
}

// parseClock reads [h:]mm:ss.fff or ,fff.
func parseClock(s string) (time.Duration, error) {
	if _, d, ok := parseClockToken(s, false); ok {
		return d, nil
	}
	return parseClockSlow(s)
}

func parseClockSlow(s string) (time.Duration, error) {
	s = strings.ReplaceAll(s, ",", ".")
	parts := strings.Split(s, ":")
	var h, m int
	var sec float64
	var err error
	switch len(parts) {
	case 3:
		if h, err = strconv.Atoi(parts[0]); err != nil {
			return 0, err
		}
		parts = parts[1:]
		fallthrough
	case 2:
		if m, err = strconv.Atoi(parts[0]); err != nil {
			return 0, err
		}
		if sec, err = strconv.ParseFloat(parts[1], 64); err != nil {
			return 0, err
		}
	default:
		return 0, errors.New("subtitles: bad time " + s)
	}
	return time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(sec*float64(time.Second)+0.5), nil
}

// parseBlocks reads SRT's and WebVTT's blank-line separated blocks, each
// with a timing line followed by its text.
func parseBlocks(text string) ([]Cue, error) {
	cues := make([]Cue, 0, min(len(text)/64+1, 16384))
	var inBuf, outBuf []byte
	var repBuf strings.Builder
	sorted := true
	var prevStart time.Duration
	for rest, more := text, true; more; {
		var block string
		if sep := strings.Index(rest, "\n\n"); sep >= 0 {
			block, rest = rest[:sep], rest[sep+2:]
		} else {
			block, more = rest, false
		}
		b := block
		for len(b) > 0 && b[0] == '\n' {
			b = b[1:]
		}
		for len(b) > 0 && b[len(b)-1] == '\n' {
			b = b[:len(b)-1]
		}
		for cur := b; len(cur) > 0; {
			var l, after string
			if nl := strings.IndexByte(cur, '\n'); nl >= 0 {
				l, after = cur[:nl], cur[nl+1:]
			} else {
				l, after = cur, ""
			}
			start, end, ok := parseTimingLineDurations(l)
			if !ok {
				cur = after
				continue
			}
			if len(cues) > 0 && start < prevStart {
				sorted = false
			}
			prevStart = start
			cues = append(cues, Cue{Start: start, End: end, Text: plainMarkupScratch(after, &inBuf, &outBuf, &repBuf)})
			break
		}
	}
	if !sorted {
		slices.SortStableFunc(cues, func(a, b Cue) int { return compareDur(a.Start, b.Start) })
	}
	return cues, nil
}

func parseSRT(text string) ([]Cue, error) { return parseBlocks(text) }

func parseVTT(text string) ([]Cue, error) {
	if !strings.HasPrefix(strings.TrimPrefix(text, "\uFEFF"), "WEBVTT") {
		return nil, errors.New("subtitles: a WebVTT file starts with WEBVTT")
	}
	return parseBlocks(text)
}

// parseASS reads an ASS or SSA file's [Events] section, finding the text
// by its Format line.
func parseASS(text string) ([]Cue, error) {
	var cues []Cue
	var assBuf strings.Builder
	inEvents := false
	// Default format: layer, start, end, style, name, marginl, marginr, marginv, effect, text
	numFields, startCol, endCol, textCol := 10, 1, 2, 9
	sorted := true
	var prevStart time.Duration
	for rest, more := text, true; more; {
		var l string
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			l, rest = rest[:nl], rest[nl+1:]
		} else {
			l, more = rest, false
		}
		l = strings.TrimSpace(l)
		if len(l) == 0 {
			continue
		}
		if l[0] == '[' {
			inEvents = strings.EqualFold(l, "[Events]")
			continue
		}
		if !inEvents {
			continue
		}
		// Fast path for standard "Dialogue:" lines.
		var val string
		isDialogue := false
		if strings.HasPrefix(l, "Dialogue:") {
			val = l[len("Dialogue:"):]
			isDialogue = true
		} else {
			key, v, ok := strings.Cut(l, ":")
			if !ok {
				continue
			}
			key = strings.TrimSpace(key)
			if strings.EqualFold(key, "format") {
				numFields, startCol, endCol, textCol = 0, -1, -1, -1
				for fv, fmore := v, true; fmore; {
					var f string
					if ci := strings.IndexByte(fv, ','); ci >= 0 {
						f, fv = fv[:ci], fv[ci+1:]
					} else {
						f, fmore = fv, false
					}
					f = strings.TrimSpace(f)
					switch {
					case strings.EqualFold(f, "start"):
						startCol = numFields
					case strings.EqualFold(f, "end"):
						endCol = numFields
					case strings.EqualFold(f, "text"):
						textCol = numFields
					}
					numFields++
				}
				continue
			}
			if !strings.EqualFold(key, "dialogue") {
				continue
			}
			val = v
			isDialogue = true
		}
		if !isDialogue || numFields <= 0 {
			continue
		}
		if cues == nil {
			cues = make([]Cue, 0, min(len(rest)/80+16, 16384))
		}
		s := strings.TrimSpace(val)
		var startStr, endStr, textStr string
		valid := true
		if numFields == 10 && startCol == 1 && endCol == 2 && textCol == 9 {
			// Fast path for the standard 10-column ASS Dialogue layout.
			c0 := strings.IndexByte(s, ',')
			if c0 < 0 {
				continue
			}
			s = s[c0+1:]
			c1 := strings.IndexByte(s, ',')
			if c1 < 0 {
				continue
			}
			startStr, s = s[:c1], s[c1+1:]
			c2 := strings.IndexByte(s, ',')
			if c2 < 0 {
				continue
			}
			endStr, s = s[:c2], s[c2+1:]
			for range 6 {
				ci := strings.IndexByte(s, ',')
				if ci < 0 {
					valid = false
					break
				}
				s = s[ci+1:]
			}
			textStr = s
		} else {
			for i := range numFields {
				var part string
				if i < numFields-1 {
					ci := strings.IndexByte(s, ',')
					if ci < 0 {
						valid = false
						break
					}
					part, s = s[:ci], s[ci+1:]
				} else {
					part = s
				}
				switch i {
				case startCol:
					startStr = part
				case endCol:
					endStr = part
				case textCol:
					textStr = part
				}
			}
		}
		if !valid {
			continue
		}
		var c Cue
		var err error
		if startCol >= 0 {
			c.Start, err = parseClock(strings.TrimSpace(startStr))
		}
		if err == nil && endCol >= 0 {
			c.End, err = parseClock(strings.TrimSpace(endStr))
		}
		if err == nil && textCol >= 0 {
			c.Text = plainASSWith(&assBuf, textStr)
		}
		if err == nil && c.Text != "" {
			if len(cues) > 0 && c.Start < prevStart {
				sorted = false
			}
			prevStart = c.Start
			cues = append(cues, c)
		}
	}
	if cues == nil && !strings.Contains(text, "[Events]") {
		return nil, errors.New("subtitles: no [Events] section")
	}
	if !sorted {
		slices.SortStableFunc(cues, func(a, b Cue) int { return compareDur(a.Start, b.Start) })
	}
	return cues, nil
}

func subtitleCodec(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".srt":
		return "subrip"
	case ".vtt":
		return "webvtt"
	case ".ssa":
		return "ssa"
	}
	return "ass"
}

func baseName(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}
