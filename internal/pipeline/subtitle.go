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
type cueStore struct {
	hasBitmap atomic.Bool // true once any embedded bitmap subtitle track is registered
	mu        sync.Mutex
	tracks    map[int][]Cue
	maxDur    map[int]time.Duration // longest cue duration per track, openEnd if any cue has openEnd
	bitmap    map[int]bool
	files     map[int]*bitmapFile
	bytes     map[int]int // bitmap tracks' pictures
	spanGen   uint64      // the generation the span was last read in
	spanOK    bool
	from      time.Duration
	to        time.Duration // openEnd once the input ended
}

func (s *cueStore) init() {
	if s.tracks == nil {
		s.tracks = map[int][]Cue{}
		s.maxDur = map[int]time.Duration{}
		s.bitmap = map[int]bool{}
		s.files = map[int]*bitmapFile{}
		s.bytes = map[int]int{}
	}
}

func (s *cueStore) recordDurLocked(track int, c Cue) {
	dur := openEnd
	if c.End != openEnd {
		dur = c.End - c.Start
	}
	if dur > s.maxDur[track] {
		s.maxDur[track] = dur
	}
}

func (s *cueStore) setBitmap(track int) {
	s.mu.Lock()
	s.init()
	s.bitmap[track] = true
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
	s.init()
	cues := s.tracks[track]
	i, _ := slices.BinarySearchFunc(cues, c.Start, func(a Cue, t time.Duration) int { return compareDur(a.Start, t) })
	for j := i; j < len(cues) && cues[j].Start == c.Start; j++ {
		if cues[j].Text == c.Text {
			return
		}
	}
	s.tracks[track] = slices.Insert(cues, i, c)
	s.recordDurLocked(track, c)
}

// addBitmap adds a bitmap track's cue, just read, which ends the cues
// before it; one with no bitmaps only ends them.
func (s *cueStore) addBitmap(track int, c Cue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.init()
	cues := s.tracks[track]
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
	s.tracks[track] = slices.Insert(cues, i, c)
	s.recordDurLocked(track, c)
	s.bytes[track] += c.size()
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
	if s.bitmap[old] {
		delete(s.tracks, old)
		delete(s.maxDur, old)
		delete(s.bytes, old)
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
	s.init()
	s.tracks[track] = cues
	s.maxDur[track] = md
	s.mu.Unlock()
}

func (s *cueStore) setFile(track int, f *bitmapFile) {
	s.mu.Lock()
	s.init()
	s.files[track] = f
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
	defer s.mu.Unlock()
	if f := s.files[track]; f != nil {
		if c, ok := f.at(t, rot); ok {
			return append(out, c)
		}
		return out
	}
	if s.bitmap[track] {
		s.prune(track, t)
	}
	cues := s.tracks[track]
	start := 0
	if md := s.maxDur[track]; md > 0 && md < openEnd && t > md {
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
	return out
}

// prune drops a bitmap track's cues that ended or start more than
// bitmapWindow from t, then the farthest while they hold too many bytes.
func (s *cueStore) prune(track int, t time.Duration) {
	cues := s.tracks[track]
	far := func(c Cue) time.Duration {
		switch {
		case c.Start > t:
			return c.Start - t
		case c.End <= t:
			return t - c.End
		}
		return 0
	}
	n := s.bytes[track]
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
	s.tracks[track], s.bytes[track] = cues, n
}

func (s *cueStore) close() {
	s.mu.Lock()
	for _, f := range s.files {
		f.close()
	}
	s.files = nil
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

// stripHTMLTags removes `</?[a-zA-Z][^>]*>` tags.
func stripHTMLTags(s string) string {
	i := strings.IndexByte(s, '<')
	if i < 0 {
		return s
	}
	var b strings.Builder
	pos := 0
	for i >= 0 {
		j := i + 1
		if j < len(s) && s[j] == '/' {
			j++
		}
		if j < len(s) && ((s[j] >= 'a' && s[j] <= 'z') || (s[j] >= 'A' && s[j] <= 'Z')) {
			if end := strings.IndexByte(s[j+1:], '>'); end >= 0 {
				if pos == 0 {
					b.Grow(len(s))
				}
				b.WriteString(s[pos:i])
				pos = j + 1 + end + 1
				if next := strings.IndexByte(s[pos:], '<'); next >= 0 {
					i = pos + next
				} else {
					i = -1
				}
				continue
			}
		}
		if next := strings.IndexByte(s[i+1:], '<'); next >= 0 {
			i = i + 1 + next
		} else {
			i = -1
		}
	}
	if pos == 0 {
		return s
	}
	b.WriteString(s[pos:])
	return b.String()
}

func plainASS(s string) string {
	if strings.IndexByte(s, '{') < 0 && strings.IndexByte(s, '\\') < 0 {
		return strings.TrimSpace(s)
	}
	var b strings.Builder
	b.Grow(len(s))
	n := len(s)
	pendingBS := false
	for i := 0; i < n; {
		c := s[i]
		if c == '{' {
			if end := strings.IndexByte(s[i+1:], '}'); end >= 0 {
				i += end + 2
				continue
			}
		}
		if pendingBS {
			pendingBS = false
			switch c {
			case 'N', 'n':
				b.WriteByte('\n')
				i++
				continue
			case 'h':
				b.WriteByte(' ')
				i++
				continue
			default:
				b.WriteByte('\\')
			}
		}
		if c == '\\' {
			pendingBS = true
			i++
			continue
		}
		start := i
		i++
		for i < n && s[i] != '{' && s[i] != '\\' {
			i++
		}
		b.WriteString(s[start:i])
	}
	if pendingBS {
		b.WriteByte('\\')
	}
	return strings.TrimSpace(b.String())
}

// plainMarkup drops SRT's and WebVTT's markup, such as <i> and <c.red>.
func plainMarkup(s string) string {
	hasLT := strings.IndexByte(s, '<') >= 0
	hasAmp := strings.IndexByte(s, '&') >= 0
	if !hasLT && !hasAmp {
		return strings.TrimSpace(s)
	}
	var b strings.Builder
	n := len(s)
	copied := 0
	for i := 0; i < n; {
		c := s[i]
		if c == '<' {
			j := i + 1
			if j < n && s[j] == '/' {
				j++
			}
			if j < n && ((s[j] >= 'a' && s[j] <= 'z') || (s[j] >= 'A' && s[j] <= 'Z')) {
				if end := strings.IndexByte(s[j+1:], '>'); end >= 0 {
					if copied == 0 && b.Cap() == 0 {
						b.Grow(n)
					}
					b.WriteString(s[copied:i])
					i = j + 1 + end + 1
					copied = i
					continue
				}
			}
			i++
			continue
		}
		if c == '&' {
			// Rare case: an HTML tag embedded inside an entity token (e.g. "&a<i>mp;").
			if hasLT && strings.IndexByte(s[i+1:min(i+6, n)], '<') >= 0 {
				return strings.TrimSpace(markupReplacer.Replace(stripHTMLTags(s)))
			}
			var rep string
			var adv int
			rest := s[i+1:]
			switch {
			case strings.HasPrefix(rest, "amp;"):
				rep, adv = "&", 5
			case strings.HasPrefix(rest, "lt;"):
				rep, adv = "<", 4
			case strings.HasPrefix(rest, "gt;"):
				rep, adv = ">", 4
			case strings.HasPrefix(rest, "nbsp;"):
				rep, adv = " ", 6
			case strings.HasPrefix(rest, "lrm;"):
				rep, adv = "", 5
			case strings.HasPrefix(rest, "rlm;"):
				rep, adv = "", 5
			}
			if adv > 0 {
				if copied == 0 && b.Cap() == 0 {
					b.Grow(n)
				}
				b.WriteString(s[copied:i])
				if rep != "" {
					b.WriteString(rep)
				}
				i += adv
				copied = i
				continue
			}
			i++
			continue
		}
		i++
		for i < n && s[i] != '<' && s[i] != '&' {
			i++
		}
	}
	if copied == 0 {
		return strings.TrimSpace(s)
	}
	b.WriteString(s[copied:])
	return strings.TrimSpace(b.String())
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

func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\f' || c == '\r'
}

// scanClockToken matches `(?:\d+:)?\d{1,2}:\d{2}[.,]\d{1,3}` at the start of s
// and returns the matched token and its end offset, or ("", 0, false).
func scanClockToken(s string) (string, int, bool) {
	n := len(s)
	i := 0
	// First digit group: hours (\d+) or minutes (\d{1,2}).
	d1Start := i
	for i < n && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	d1 := i - d1Start
	if d1 == 0 || i >= n || s[i] != ':' {
		return "", 0, false
	}
	i++ // skip ':'

	// Second digit group: minutes (\d{1,2}) if followed by ':', else seconds (\d{2}).
	d2Start := i
	for i < n && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	d2 := i - d2Start
	if i < n && s[i] == ':' {
		if d2 < 1 || d2 > 2 {
			return "", 0, false
		}
		i++ // skip second ':'
		// Seconds: exactly 2 digits.
		if i+2 > n || s[i] < '0' || s[i] > '9' || s[i+1] < '0' || s[i+1] > '9' {
			return "", 0, false
		}
		i += 2
	} else {
		if d1 > 2 || d2 != 2 {
			return "", 0, false
		}
	}
	if i >= n || (s[i] != '.' && s[i] != ',') {
		return "", 0, false
	}
	i++ // skip '.' or ','
	fracStart := i
	for i < n && i-fracStart < 3 && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == fracStart {
		return "", 0, false
	}
	return s[:i], i, true
}

// parseTimingLine matches
// `^\s*((?:\d+:)?\d{1,2}:\d{2}[.,]\d{1,3})\s*-->\s*((?:\d+:)?\d{1,2}:\d{2}[.,]\d{1,3})`.
func parseTimingLine(l string) (startStr, endStr string, ok bool) {
	if strings.Index(l, "-->") < 0 {
		return "", "", false
	}
	i := 0
	for i < len(l) && isASCIISpace(l[i]) {
		i++
	}
	t1, adv, ok := scanClockToken(l[i:])
	if !ok {
		return "", "", false
	}
	i += adv
	for i < len(l) && isASCIISpace(l[i]) {
		i++
	}
	if !strings.HasPrefix(l[i:], "-->") {
		return "", "", false
	}
	i += 3
	for i < len(l) && isASCIISpace(l[i]) {
		i++
	}
	t2, _, ok := scanClockToken(l[i:])
	if !ok {
		return "", "", false
	}
	return t1, t2, true
}

func parseUintASCII(s string) (int64, bool) {
	if len(s) == 0 || len(s) > 9 {
		return 0, false
	}
	var v int64
	for i := range len(s) {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int64(c-'0')
	}
	return v, true
}

// scanClockDuration matches `(?:\d+:)?\d{1,2}:\d{2}[.,]\d{1,3}` at the start
// of s and computes its duration in a single pass.
func scanClockDuration(s string) (d time.Duration, adv int, ok bool) {
	n := len(s)
	i := 0
	var v1 int64
	d1Start := i
	for i < n && s[i] >= '0' && s[i] <= '9' {
		v1 = v1*10 + int64(s[i]-'0')
		i++
	}
	d1 := i - d1Start
	if d1 == 0 || i >= n || s[i] != ':' {
		return 0, 0, false
	}
	i++ // skip ':'

	var v2 int64
	d2Start := i
	for i < n && s[i] >= '0' && s[i] <= '9' {
		v2 = v2*10 + int64(s[i]-'0')
		i++
	}
	d2 := i - d2Start
	var h, m, sec int64
	if i < n && s[i] == ':' {
		if d2 < 1 || d2 > 2 {
			return 0, 0, false
		}
		i++ // skip second ':'
		if i+2 > n || s[i] < '0' || s[i] > '9' || s[i+1] < '0' || s[i+1] > '9' {
			return 0, 0, false
		}
		h, m, sec = v1, v2, int64(s[i]-'0')*10+int64(s[i+1]-'0')
		i += 2
	} else {
		if d1 > 2 || d2 != 2 {
			return 0, 0, false
		}
		m, sec = v1, v2
	}
	if i >= n || (s[i] != '.' && s[i] != ',') {
		return 0, 0, false
	}
	i++ // skip '.' or ','
	var frac int64
	fracStart := i
	for i < n && i-fracStart < 3 && s[i] >= '0' && s[i] <= '9' {
		frac = frac*10 + int64(s[i]-'0')
		i++
	}
	fracLen := i - fracStart
	if fracLen == 0 {
		return 0, 0, false
	}
	if d1 > 9 {
		dur, err := parseClockSlow(s[:i])
		if err != nil {
			return 0, 0, false
		}
		return dur, i, true
	}
	var nanos int64
	switch fracLen {
	case 1:
		nanos = frac * 100_000_000
	case 2:
		nanos = frac * 10_000_000
	case 3:
		nanos = frac * 1_000_000
	}
	return time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(sec)*time.Second + time.Duration(nanos), i, true
}

// parseTimingLineDurations parses SRT/WebVTT timing lines directly to durations.
func parseTimingLineDurations(l string) (start, end time.Duration, ok bool) {
	if strings.Index(l, "-->") < 0 {
		return 0, 0, false
	}
	i := 0
	for i < len(l) && isASCIISpace(l[i]) {
		i++
	}
	d1, adv, ok := scanClockDuration(l[i:])
	if !ok {
		return 0, 0, false
	}
	i += adv
	for i < len(l) && isASCIISpace(l[i]) {
		i++
	}
	if !strings.HasPrefix(l[i:], "-->") {
		return 0, 0, false
	}
	i += 3
	for i < len(l) && isASCIISpace(l[i]) {
		i++
	}
	d2, _, ok := scanClockDuration(l[i:])
	if !ok {
		return 0, 0, false
	}
	return d1, d2, true
}

// parseClock reads [h:]mm:ss.fff or ,fff.
func parseClock(s string) (time.Duration, error) {
	if d, adv, ok := scanClockDuration(s); ok && adv == len(s) {
		return d, nil
	}
	c1 := strings.IndexByte(s, ':')
	if c1 < 0 {
		return 0, errors.New("subtitles: bad time " + strings.ReplaceAll(s, ",", "."))
	}
	rest := s[c1+1:]
	c2 := strings.IndexByte(rest, ':')
	var h, m int64
	var secStr string
	var ok bool
	if c2 >= 0 {
		if strings.IndexByte(rest[c2+1:], ':') >= 0 {
			return 0, errors.New("subtitles: bad time " + strings.ReplaceAll(s, ",", "."))
		}
		if h, ok = parseUintASCII(s[:c1]); !ok {
			return parseClockSlow(s)
		}
		if m, ok = parseUintASCII(rest[:c2]); !ok {
			return parseClockSlow(s)
		}
		secStr = rest[c2+1:]
	} else {
		if m, ok = parseUintASCII(s[:c1]); !ok {
			return parseClockSlow(s)
		}
		secStr = rest
	}
	dot := -1
	for i := range len(secStr) {
		c := secStr[i]
		if c == '.' || c == ',' {
			if dot >= 0 {
				return parseClockSlow(s)
			}
			dot = i
		} else if c < '0' || c > '9' {
			return parseClockSlow(s)
		}
	}
	wholeStr, fracStr := secStr, ""
	if dot >= 0 {
		wholeStr, fracStr = secStr[:dot], secStr[dot+1:]
	}
	if (len(wholeStr) == 0 && len(fracStr) == 0) || len(wholeStr) > 6 || len(fracStr) > 6 {
		return parseClockSlow(s)
	}
	var whole, nanos int64
	if len(wholeStr) > 0 {
		if whole, ok = parseUintASCII(wholeStr); !ok {
			return parseClockSlow(s)
		}
	}
	if len(fracStr) > 0 {
		f, ok := parseUintASCII(fracStr)
		if !ok {
			return parseClockSlow(s)
		}
		mul := int64(1_000_000_000)
		for range len(fracStr) {
			mul /= 10
		}
		nanos = f * mul
	}
	return time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(whole)*time.Second + time.Duration(nanos), nil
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
	sorted := true
	var prevStart time.Duration
	for rest, more := text, true; more; {
		var block string
		if sep := strings.Index(rest, "\n\n"); sep >= 0 {
			block, rest = rest[:sep], rest[sep+2:]
		} else {
			block, more = rest, false
		}
		b := strings.Trim(block, "\n")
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
			cues = append(cues, Cue{Start: start, End: end, Text: plainMarkup(after)})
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
			c.Text = plainASS(textStr)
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
