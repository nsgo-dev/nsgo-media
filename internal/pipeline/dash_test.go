package pipeline

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// singleFile joins the segments of dash/'s representation rep into one
// file, as on-demand DASH serves it, with a sidx when index is set, which
// ends at the offset end; with uneven, representation 1's takes two segments
// for one. With joined, the segments keep the styp and sidx each has of its
// own. pad bytes in a free box follow each segment, so the
// file outgrows what the readers buffer.
func singleFile(t *testing.T, rep, pad int, l dashLayout) (data []byte, end int) {
	t.Helper()
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join(testdata(), "dash", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	names, err := filepath.Glob(filepath.Join(testdata(), "dash", fmt.Sprintf("chunk-%d-*.m4s", rep)))
	if err != nil || len(names) == 0 {
		t.Fatalf("no segments of %d: %v", rep, err)
	}
	slices.Sort(names)
	be := binary.BigEndian
	var sidx, media []byte
	size := 0
	for i, name := range names {
		again := l.uneven && rep == 1 && i%2 == 1
		if !again {
			size = len(media)
		}
		for b := read(filepath.Base(name)); len(b) >= 8; {
			n := be.Uint32(b)
			if kind := string(b[4:8]); l.joined && (kind == "styp" || kind == "sidx") {
				media = append(media, b[:n]...)
			}
			switch string(b[4:8]) {
			case "sidx": // a version 1 box of one reference
				if sidx == nil {
					sidx = append(sidx, b[:36]...)
					sidx = append(sidx, 0, 0, 0, 0)
				}
				if again {
					was := sidx[len(sidx)-8:]
					be.PutUint32(was, be.Uint32(was)+be.Uint32(b[44:]))
				} else {
					sidx = append(sidx, b[40:52]...)
					sidx[39]++
				}
			case "moof", "mdat":
				media = append(media, b[:n]...)
			}
			b = b[n:]
		}
		if pad > 0 {
			media = append(be.AppendUint32(media, uint32(pad)), "free"...)
			media = append(media, make([]byte, pad-8)...)
		}
		be.PutUint32(sidx[len(sidx)-12:], uint32(len(media)-size))
	}
	be.PutUint32(sidx, uint32(len(sidx)))
	data = read(fmt.Sprintf("init-%d.m4s", rep))
	if l.index {
		data = append(data, sidx...)
	}
	return append(data, media...), len(data)
}

// dashLayout is how singleFileServer serves dash/.
type dashLayout struct {
	name      string
	segmented bool // as dash/ is, in numbered segments
	index     bool // the files have a sidx
	uneven    bool // which is not the same in each video
	joined    bool // each segment in the files has its own
	base      bool // the manifest names its range
	noRange   bool // the server ignores Range
}

var dashLayouts = []dashLayout{
	{name: "segments", segmented: true},
	{name: "SegmentBase", index: true, base: true},
	{name: "BaseURL", index: true},
	{name: "uneven segments", index: true, uneven: true},
	{name: "no index"},
	{name: "joined segments", joined: true},
	{name: "no ranges", index: true, base: true, noRange: true},
}

// singleFileServer serves dash/ laid out as l and gives its manifest's URL.
func singleFileServer(t *testing.T, l dashLayout, pad int) string {
	t.Helper()
	if !ffmpeg.HasDemuxer("dash") {
		t.Skip("the FFmpeg loaded has no DASH demuxer: set NSGO_MEDIA_FFMPEG to libraries tools/ffmpeg built")
	}
	if l.segmented {
		return streamServer(t, nil).URL + "/dash/manifest.mpd"
	}
	return streamServer(t, singleFiles(t, l, pad)).URL + "/one/manifest.mpd"
}

// singleFiles serves dash/ as single files laid out as l, with their
// manifest at /one/manifest.mpd.
func singleFiles(t *testing.T, l dashLayout, pad int) map[string]http.HandlerFunc {
	t.Helper()
	var m strings.Builder
	m.WriteString(`<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT6S" minBufferTime="PT2S"><Period>`)
	handlers := map[string]http.HandlerFunc{}
	for rep, set := range []string{
		`<AdaptationSet mimeType="video/mp4"><Representation id="0" bandwidth="120000" width="320" height="180">`,
		`<Representation id="1" bandwidth="40000" width="160" height="90">`,
		`</AdaptationSet><AdaptationSet mimeType="audio/mp4"><Representation id="2" bandwidth="32000">`,
	} {
		data, end := singleFile(t, rep, pad, l)
		fmt.Fprintf(&m, `%s<BaseURL>%d.mp4</BaseURL>`, set, rep)
		if l.base {
			fmt.Fprintf(&m, `<SegmentBase indexRange="800-%d"/>`, end-1)
		}
		m.WriteString(`</Representation>`)
		handlers[fmt.Sprintf("/one/%d.mp4", rep)] = func(w http.ResponseWriter, r *http.Request) {
			if l.noRange {
				r.Header.Del("Range")
			} else if rng := r.Header.Get("Range"); l.index && (rng == "" || strings.HasSuffix(rng, "-")) {
				t.Errorf("%s was asked for bytes %q: a file with an index is read in segments", r.URL.Path, rng)
			}
			http.ServeContent(w, r, r.URL.Path, time.Time{}, bytes.NewReader(data))
		}
	}
	m.WriteString(`</AdaptationSet></Period></MPD>`)
	handlers["/one/manifest.mpd"] = func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, m.String()) }
	return handlers
}

// landsAt waits for a seek's first frame, which must be the one at want,
// and its first sound, which must be from there too.
func landsAt(t *testing.T, p *Pipeline, want time.Duration) {
	t.Helper()
	const near = 25 * time.Millisecond
	run(t, p, 5*time.Second, func(s Status) bool { return s.Frame != nil || s.Ended })
	if got := shownPTS(p); got < want-near || got > want+near {
		t.Fatalf("the seek to %v shows %v", want, got)
	}
	var sound time.Duration
	run(t, p, 5*time.Second, func(Status) bool {
		p.ring.mu.Lock()
		defer p.ring.mu.Unlock()
		if len(p.ring.chunks) > 0 {
			sound = p.ring.chunks[0].pts - p.start
			return true
		}
		return p.ring.eof
	})
	if want < 5900*time.Millisecond && (sound < want-near || sound > want+near) {
		t.Fatalf("the seek to %v sounds from %v", want, sound)
	}
}

// endRead waits until the demuxer read everything.
func endRead(t *testing.T, p *Pipeline) {
	t.Helper()
	run(t, p, 5*time.Second, func(Status) bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.demuxEOF()
	})
}

// playsOut plays from the time from to the end of dash/, 6 s.
func playsOut(t *testing.T, p *Pipeline, ev *events, from time.Duration) {
	t.Helper()
	began := time.Now()
	p.SetPaused(false)
	run(t, p, 10*time.Second, func(s Status) bool { return s.Ended })
	if took := time.Since(began); took < 5800*time.Millisecond-from {
		t.Errorf("playing from %v ended after %v", from, took)
	}
	if got := shownPTS(p); got < 5900*time.Millisecond {
		t.Errorf("ended at %v, want 6 s", got)
	}
	if errs := ev.errors(); len(errs) != 0 {
		t.Errorf("the seeks gave %v", errs)
	}
}

// TestDASHSeek seeks in each layout: every seek must show its frame, and
// the last play on to the end.
func TestDASHSeek(t *testing.T) {
	const ms = time.Millisecond
	type step struct {
		to   time.Duration
		then string // "" to check where it lands, "end" to read all too, "go" to seek on
	}
	for _, l := range dashLayouts {
		t.Run(l.name, func(t *testing.T) {
			t.Parallel()
			manifest := singleFileServer(t, l, 200<<10)
			for _, c := range []struct {
				name  string
				steps []step
			}{
				{"forward", []step{{4420 * ms, ""}}},
				{"back", []step{{3020 * ms, ""}, {2020 * ms, ""}}},
				{"back from the end", []step{{5020 * ms, "end"}, {3420 * ms, ""}}},
				{"to the start", []step{{5020 * ms, "end"}, {20 * ms, ""}, {4420 * ms, ""}}},
				{"near and past the end", []step{{5820 * ms, "end"}, {9000 * ms, "end"}, {4420 * ms, ""}}},
				{"several", []step{{5020 * ms, "end"}, {1020 * ms, "go"}, {4420 * ms, "go"}, {2020 * ms, "go"}, {3420 * ms, ""}}},
			} {
				t.Run(c.name, func(t *testing.T) {
					t.Parallel()
					var ev events
					p := open(t, manifest, &ev)
					for _, s := range c.steps {
						p.Seek(s.to, true)
						if s.then == "go" {
							run(t, p, 5*time.Second, func(Status) bool { return true })
							continue
						}
						landsAt(t, p, min(s.to, 5980*ms))
						if s.then == "end" {
							endRead(t, p)
						}
					}
					playsOut(t, p, &ev, c.steps[len(c.steps)-1].to)
				})
			}
			t.Run("playing", func(t *testing.T) {
				t.Parallel()
				var ev events
				p := open(t, manifest, &ev)
				p.SetPaused(false)
				run(t, p, 5*time.Second, func(s Status) bool { return s.Position > 300*ms })
				p.Seek(5020*ms, true)
				endRead(t, p)
				p.Seek(3420*ms, true)
				run(t, p, 5*time.Second, func(s Status) bool { return s.Frame != nil || s.Ended })
				if got := shownPTS(p); got < 3395*ms || got > 3445*ms {
					t.Fatalf("the seek to 3.42 s shows %v", got)
				}
				playsOut(t, p, &ev, 3420*ms)
			})
			t.Run("variants", func(t *testing.T) {
				t.Parallel()
				var ev events
				p := open(t, manifest, &ev)
				p.Seek(5020*ms, true)
				landsAt(t, p, 5020*ms)
				endRead(t, p)
				p.Seek(3420*ms, true)
				landsAt(t, p, 3420*ms)
				vs := p.info.Variants()
				for _, v := range []Track{vs[0], vs[1]} {
					if v.ID == p.VideoTrack() {
						continue
					}
					if err := p.SelectVariant(v.ID); err != nil {
						t.Fatal(err)
					}
					landsAt(t, p, 3420*ms)
					if w := p.Shown().Image.Rect.Dx(); w != v.Width {
						t.Errorf("the picture is %d wide after choosing %d", w, v.Width)
					}
				}
				playsOut(t, p, &ev, 3420*ms)
			})
		})
	}
}

// TestDASHSeekInterruptsARead seeks back while a file's download stalls
// within a segment: the read that breaks off must not break the demuxer.
func TestDASHSeekInterruptsARead(t *testing.T) {
	for _, l := range dashLayouts {
		if l.segmented {
			continue // its files are too short to stall in
		}
		t.Run(l.name, func(t *testing.T) {
			// Each second is 3 MB, more than is read ahead on opening.
			manifest := singleFileServer(t, l, 3<<20)
			b := blockReads(t, 7<<20)
			var ev events
			p := open(t, manifest, &ev)
			t.Cleanup(b.release) // before Close, which waits for the read
			select {
			case <-b.blocked:
			case <-time.After(5 * time.Second):
				t.Fatal("no read reached the offset")
			}
			time.AfterFunc(50*time.Millisecond, b.release)
			p.Seek(1020*time.Millisecond, true)
			landsAt(t, p, 1020*time.Millisecond)
			p.Seek(5020*time.Millisecond, true)
			landsAt(t, p, 5020*time.Millisecond)
			playsOut(t, p, &ev, 5020*time.Millisecond)
		})
	}
}

// TestDASHSeekInterruptsOpening seeks while an earlier seek's opening of a
// file read whole stalls: the next must open it from its start.
func TestDASHSeekInterruptsOpening(t *testing.T) {
	for _, l := range dashLayouts {
		if l.segmented || l.index && !l.noRange {
			continue // nothing is opened anew at its head
		}
		t.Run(l.name, func(t *testing.T) {
			manifest := singleFileServer(t, l, 200<<10)
			b := blockReads(t, 400) // within the moov
			b.taken.Store(true)     // not on opening
			var ev events
			p := open(t, manifest, &ev)
			t.Cleanup(b.release) // before Close, which waits for the read
			p.Seek(5020*time.Millisecond, true)
			endRead(t, p)
			b.taken.Store(false)
			p.Seek(1020*time.Millisecond, true)
			select {
			case <-b.blocked:
			case <-time.After(5 * time.Second):
				t.Fatal("no read reached the offset")
			}
			p.Seek(4420*time.Millisecond, true)
			b.release()
			landsAt(t, p, 4420*time.Millisecond)
			playsOut(t, p, &ev, 4420*time.Millisecond)
		})
	}
}

func TestRewriteDASHFindsFiles(t *testing.T) {
	in := `<MPD type="static"><BaseURL>v/</BaseURL><Period>
<AdaptationSet contentType="video">
<Representation id="a" mimeType="video/mp4"><BaseURL>a.mp4</BaseURL><BaseURL>https://b.example.com/a.mp4</BaseURL><SegmentBase indexRange="700-899"><Initialization range="0-699"/></SegmentBase></Representation>
<Representation id="b"><BaseURL>b.webm</BaseURL></Representation>
<Representation id="c"><BaseURL>c/</BaseURL><SegmentList><SegmentURL media="1.m4s"/></SegmentList></Representation>
</AdaptationSet>
<AdaptationSet mimeType="audio/mp4"><SegmentTemplate media="$Number$.m4s"/><Representation id="d"><BaseURL>d/</BaseURL></Representation></AdaptationSet>
<AdaptationSet mimeType="text/vtt"><Representation id="e"><BaseURL>e.vtt</BaseURL></Representation></AdaptationSet>
</Period></MPD>`
	out, _, files, err := rewriteDASH([]byte(in), "https://example.com/m/manifest.mpd")
	if err != nil {
		t.Fatal(err)
	}
	want := []dashFile{
		{url: "https://example.com/m/v/a.mp4", kind: "video", indexEnd: 900},
		{url: "https://example.com/m/v/b.webm", kind: "video"},
		{url: "https://example.com/m/v/e.vtt", kind: "text"},
	}
	for i, f := range files {
		if !strings.HasPrefix(string(out[f.at:]), "</Representation>") {
			t.Errorf("file %d ends at %q", i, out[f.at:min(int(f.at)+20, len(out))])
		}
		files[i].at = 0
	}
	if !slices.Equal(files, want) {
		t.Errorf("files %+v, want %+v", files, want)
	}
}

func TestParseMP4Index(t *testing.T) {
	const keyed = 1 << 31
	sidx := func(refs ...uint32) []byte {
		b := binary.BigEndian.AppendUint32(nil, uint32(32+4*len(refs)))
		b = append(b, "sidx\x00\x00\x00\x00\x00\x00\x00\x01"...)
		for _, v := range []uint32{1000, 80, 10, uint32(len(refs) / 3)} { // timescale, start, first offset, count
			b = binary.BigEndian.AppendUint32(b, v)
		}
		for _, v := range refs {
			b = binary.BigEndian.AppendUint32(b, v)
		}
		return b
	}
	head := []byte("\x00\x00\x00\x08ftyp\x00\x00\x00\x08moov")
	at := func(refs ...uint32) []byte { return append(slices.Clone(head), sidx(refs...)...) }

	full := at(100, 2000, keyed, 50, 1000, 0, 70, 2000, keyed)
	x, _ := parseMP4Index(full, 0)
	if x == nil {
		t.Fatal("no index")
	}
	off := int64(len(full)) + 10
	want := []fileSegment{{off, off + 150, 80 * time.Millisecond}, {off + 150, off + 220, 3080 * time.Millisecond}}
	if !bytes.Equal(x.init, head) || x.end != 5080*time.Millisecond || !slices.Equal(x.segments, want) {
		t.Errorf("index %+v, want segments %v", x, want)
	}
	var b bytes.Buffer
	x.writeTemplate(&b, 3)
	if got, want := b.String(), `<SegmentTemplate timescale="1000000" startNumber="1" initialization="/nsgo-media/segments/3/init" media="/nsgo-media/segments/3/$Number$"><SegmentTimeline><S t="80000" d="3000000"/><S t="3080000" d="2000000"/></SegmentTimeline></SegmentTemplate>`; got != want {
		t.Errorf("template %s, want %s", got, want)
	}

	if x, need := parseMP4Index(full[:len(full)-20], 0); x != nil || need != int64(len(full)) {
		t.Errorf("a cut index gave %+v and needs %d, want %d", x, need, len(full))
	}
	if x, _ := parseMP4Index(at(100, 2000, 0, 50, 1000, 0), 0); x == nil || len(x.segments) != 2 {
		t.Errorf("an index silent on keyframes gave %+v, want 2 segments", x)
	}
	for name, b := range map[string][]byte{
		"an index of indexes": at(keyed|100, 2000, keyed),
		"no references":       at(),
		"no moov":             sidx(100, 2000, keyed),
		"no index":            append(slices.Clone(head), "\x00\x00\x00\x08moof"...),
		"a cut box":           head[:12],
		"nothing":             nil,
	} {
		if x, need := parseMP4Index(b, 0); x != nil || need != 0 {
			t.Errorf("%s gave %+v and needs %d", name, x, need)
		}
	}
}

func TestAlignSegments(t *testing.T) {
	const ms = time.Millisecond
	file := func(end time.Duration, starts ...time.Duration) *indexedFile {
		x := &indexedFile{end: end}
		for i, s := range starts {
			x.segments = append(x.segments, fileSegment{int64(100 * i), int64(100*i + 100), s})
		}
		return x
	}
	a := file(8010*ms, 0, 2000*ms, 4000*ms, 6000*ms, 8000*ms)
	b := file(8*time.Second, 80*ms, 1080*ms, 4080*ms, 5080*ms, 6080*ms)
	alignSegments([]*indexedFile{a, b})
	for i, want := range [][]fileSegment{
		{{0, 200, 80 * ms}, {200, 300, 4080 * ms}, {300, 500, 6080 * ms}},
		{{0, 200, 80 * ms}, {200, 400, 4080 * ms}, {400, 500, 6080 * ms}},
	} {
		x := []*indexedFile{a, b}[i]
		if !slices.Equal(x.segments, want) || x.end != 8010*ms {
			t.Errorf("file %d has %v to %v, want %v", i, x.segments, x.end, want)
		}
	}
}

func TestParseWebMIndex(t *testing.T) {
	el := func(id string, data ...string) string {
		d := strings.Join(data, "")
		return id + string([]byte{0x40 | byte(len(d)>>8), byte(len(d))}) + d
	}
	cue := func(ms, cluster string) string {
		return el("\xbb", el("\xb3", ms), el("\xb7", el("\xf7", "\x01"), el("\xf1", cluster)))
	}
	file := func(cues string) (head string, base int64) {
		start := el("\x1a\x45\xdf\xa3", "") + "\x18\x53\x80\x67\x01\xff\xff\xff\xff\xff\xff\xff"
		return start + el("\x15\x49\xa9\x66", el("\x2a\xd7\xb1", "\x0f\x42\x40"), el("\x44\x89", "\x45\xbb\x80\x00")) + cues, int64(len(start))
	}
	// 6 s, with clusters at 0, 2 and 4 s, the second holding two keyframes.
	head, base := file(el("\x1c\x53\xbb\x6b", cue("\x00", "\x02\x00"), cue("\x07\xd0", "\x03\x00"), cue("\x0b\xb8", "\x03\x00"), cue("\x0f\xa0", "\x04\x00")))
	x, _ := parseWebMIndex([]byte(head), 5000)
	if x == nil {
		t.Fatal("no index")
	}
	want := []fileSegment{{base + 0x200, base + 0x300, 0}, {base + 0x300, base + 0x400, 2 * time.Second}, {base + 0x400, 5000, 4 * time.Second}}
	if x.end != 6*time.Second || !slices.Equal(x.segments, want) || string(x.init) != head[:strings.Index(head, "\x1c\x53\xbb\x6b")] {
		t.Errorf("index %+v, want segments %v", x, want)
	}
	if x, need := parseWebMIndex([]byte(head[:len(head)-10]), 5000); x != nil || need != int64(len(head)) {
		t.Errorf("a cut index gave %+v and needs %d, want %d", x, need, len(head))
	}
	backward, _ := file(el("\x1c\x53\xbb\x6b", cue("\x00", "\x03\x00"), cue("\x07\xd0", "\x02\x00")))
	clusters, _ := file(el("\x1f\x43\xb6\x75", "x"))
	for name, h := range map[string]string{"clusters out of order": backward, "clusters first": clusters, "a cut header": head[:3], "nothing": ""} {
		if x, need := parseWebMIndex([]byte(h), 5000); x != nil || need != 0 {
			t.Errorf("%s gave %+v and needs %d", name, x, need)
		}
	}
	if x, _ := parseWebMIndex([]byte(head), 1000); x != nil {
		t.Errorf("clusters past the file's end gave %+v", x)
	}
}

// TestFileSourceHidesIndexes reads a file whole, with a sidx in each of its
// segments, and again from within one.
func TestFileSourceHidesIndexes(t *testing.T) {
	data, _ := singleFile(t, 0, 100, dashLayout{joined: true})
	want := bytes.ReplaceAll(data, []byte("sidx"), []byte("free"))
	if bytes.Equal(data, want) {
		t.Fatal("the file has no sidx")
	}
	srv := streamServer(t, map[string]http.HandlerFunc{"/v.mp4": func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "v.mp4", time.Time{}, bytes.NewReader(data))
	}})
	a := newAdaptiveStream(t.Context(), httpClient, "dash", nil)
	a.unindexed = true
	src, err := a.open(mapURL(srv.URL+"/v.mp4"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { src.(io.Closer).Close() }()
	if got, err := io.ReadAll(src); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("read %d bytes, %v, want %d with no sidx", len(got), err, len(want))
	}
	back := int64(bytes.LastIndex(data, []byte("sidx"))) + 1
	if at, err := src.Seek(back, io.SeekStart); at != back || err != nil {
		t.Fatalf("seeking back gave %d, %v", at, err)
	}
	if got, err := io.ReadAll(src); err != nil || !bytes.Equal(got, want[back:]) {
		t.Fatalf("read %d bytes from %d, %v, want %d", len(got), back, err, len(want)-int(back))
	}
}
