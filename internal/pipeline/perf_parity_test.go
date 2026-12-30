package pipeline

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/audioout"
)

func rotateRef(dst, src []byte, w, h, deg int) {
	for y := range h {
		for x := range w {
			so := (y*w + x) * 4
			var dx, dy, dw int
			switch deg {
			case 90:
				dx, dy, dw = h-1-y, x, h
			case 180:
				dx, dy, dw = w-1-x, h-1-y, w
			case 270:
				dx, dy, dw = y, w-1-x, h
			}
			do := (dy*dw + dx) * 4
			copy(dst[do:do+4], src[so:so+4])
		}
	}
}

func TestRotateParity(t *testing.T) {
	dims := [][2]int{{1, 1}, {3, 5}, {32, 32}, {33, 65}, {67, 53}, {160, 90}, {333, 241}}
	for _, d := range dims {
		w, h := d[0], d[1]
		src := make([]byte, w*h*4)
		for i := range w * h {
			binary.LittleEndian.PutUint32(src[i*4:], uint32(0x10203040+i*17))
		}
		for _, deg := range []int{90, 180, 270} {
			got := make([]byte, len(src))
			want := make([]byte, len(src))
			rotate(got, src, w, h, deg)
			rotateRef(want, src, w, h, deg)
			if !bytes.Equal(got, want) {
				t.Fatalf("rotate %dx%d deg=%d mismatch", w, h, deg)
			}
		}
	}
}

func TestSubtitleParsersParity(t *testing.T) {
	refTiming := regexp.MustCompile(`^\s*((?:\d+:)?\d{1,2}:\d{2}[.,]\d{1,3})\s*-->\s*((?:\d+:)?\d{1,2}:\d{2}[.,]\d{1,3})`)
	lines := []string{
		"00:00:01,234 --> 00:00:02,500",
		"  01:02.5 --> 1:02:03.456 align:start position:10%",
		"123:45:59.9 --> 124:00:00,001",
		"1",
		"Hello --> world",
		"00:01:02.3456 --> 00:01:03.000",
		"00:1:02.34 --> 00:02:03.45",
		"000:02.34 --> 00:03.45",
		"00:02.34 --> bad",
		"",
	}
	for _, l := range lines {
		want := refTiming.FindStringSubmatch(l)
		t1, t2, ok := parseTimingLine(l)
		if (want != nil) != ok {
			t.Fatalf("parseTimingLine(%q) ok=%v, want %v", l, ok, want != nil)
		}
		if ok && (t1 != want[1] || t2 != want[2]) {
			t.Fatalf("parseTimingLine(%q) = (%q,%q), want (%q,%q)", l, t1, t2, want[1], want[2])
		}
	}

	clocks := []string{
		"00:00:00,000",
		"00:00:01.2",
		"0:02:03.45",
		"12:34:56,789",
		"05:06.123",
		"100:00:00.000",
		"00:00:01.123456",
		"00:00:01.1234567",
		"00:00:05",
		"bad",
		"1:2:3:4",
	}
	for _, s := range clocks {
		got, err1 := parseClock(s)
		want, err2 := parseClockSlow(s)
		if (err1 != nil) != (err2 != nil) || got != want {
			t.Fatalf("parseClock(%q) = (%v, %v), want (%v, %v)", s, got, err1, want, err2)
		}
	}

	// Unsorted SRT with CRLF and HTML markup.
	srt := normalizeNewlines("2\r\n00:00:05,000 --> 00:00:07,500\r\n<b>Second</b>\r\n\r\n1\r\n00:00:01,100 --> 00:00:03,200\r\n<i>First</i> &amp; line\r\npart 2\r\n")
	cues, err := parseSRT(srt)
	if err != nil || len(cues) != 2 {
		t.Fatalf("parseSRT got %v, %v", cues, err)
	}
	if cues[0].Start != 1100*time.Millisecond || cues[0].End != 3200*time.Millisecond || cues[0].Text != "First & line\npart 2" {
		t.Fatalf("cue[0] = %+v", cues[0])
	}
	if cues[1].Start != 5*time.Second || cues[1].End != 7500*time.Millisecond || cues[1].Text != "Second" {
		t.Fatalf("cue[1] = %+v", cues[1])
	}

	// ASS with custom Format order, commas in text, and out-of-order entries.
	ass := "[Events]\nFormat: Start, End, Text\nDialogue: 0:00:04.00, 0:00:05.50, {\\i1}Later, line\\Ntwo\nDialogue: 0:00:01.25, 0:00:02.75, Earlier\n"
	acues, err := parseASS(ass)
	if err != nil || len(acues) != 2 {
		t.Fatalf("parseASS got %v, %v", acues, err)
	}
	if acues[0].Start != 1250*time.Millisecond || acues[0].Text != "Earlier" {
		t.Fatalf("acues[0] = %+v", acues[0])
	}
	if acues[1].Start != 4*time.Second || acues[1].End != 5500*time.Millisecond || acues[1].Text != "Later, line\ntwo" {
		t.Fatalf("acues[1] = %+v", acues[1])
	}

	if got := assText(`1,0,Default,,0,0,0,,{\an8}Hi, there\Nok`, 9); got != "Hi, there\nok" {
		t.Fatalf("assText = %q", got)
	}
	if got := assText("short,line", 9); got != "" {
		t.Fatalf("short assText = %q", got)
	}
}

func TestRewriteHLSFastPathParity(t *testing.T) {
	bases := []string{
		"https://cdn.example.com/a/b/index.m3u8",
		"https://cdn.example.com/a/b/index.m3u8?token=xyz",
		"https://cdn.example.com/index.m3u8",
		"http://example.com:8080/live/stream.m3u8",
		"https://cdn.example.com/a/../b/index.m3u8",
	}
	refs := []string{
		"seg_001.ts",
		"sub/seg_002.ts",
		"../keys/k.bin",
		"/root/seg.ts",
		"seg.ts?k=v",
		"https://other.example.com/x.ts",
		"data:text/plain;base64,QQ==",
	}
	for _, base := range bases {
		baseURL, _ := parseURL(base)
		mappedDir := mappedBaseDir(baseURL)
		for _, ref := range refs {
			got := resolveWithBase(baseURL, base, mappedDir, ref)
			want := resolve(base, ref)
			if got != want {
				t.Fatalf("base=%q ref=%q: got %q, want %q", base, ref, got, want)
			}
		}
	}
}

func TestSegmentSourceCompactionAndSeek(t *testing.T) {
	payload := make([]byte, maxSegmentBuffer+512<<10)
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}
	s := &segmentSource{
		size: int64(len(payload)),
		bw:   new(bandwidth),
		done: make(chan struct{}),
	}
	s.cond = sync.NewCond(&s.mu)
	go s.download(&chunkedBody{data: payload, step: 64 << 10}, -1, time.Now())

	var got []byte
	buf := make([]byte, 32<<10)
	// Read first 32 KiB, then seek forward 1024 bytes, then read rest.
	n, err := io.ReadFull(s, buf)
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, buf[:n]...)
	if pos, err := s.Seek(1024, io.SeekCurrent); err != nil || pos != int64(n+1024) {
		t.Fatalf("Seek = (%d, %v)", pos, err)
	}
	got = append(got, payload[n:n+1024]...)
	rest, err := io.ReadAll(s)
	if err != nil {
		t.Fatal(err)
	}
	<-s.done
	got = append(got, rest...)
	if !bytes.Equal(got, payload) {
		t.Fatalf("streamed data mismatch: got %d bytes, want %d", len(got), len(payload))
	}
}

func TestRewriteDASHParity(t *testing.T) {
	in := `<?xml version="1.0" encoding="utf-8"?>
<!-- <BaseURL>https://evil.example.com/</BaseURL> -->
<mpd:MPD xmlns:mpd="urn:mpeg:dash:schema:mpd:2011" type="dynamic">
  <Location>https://cdn.example.com/loc.mpd?a=1&amp;b=2</Location>
  <mpd:BaseURL>https://cdn.example.com/v/?k=1&amp;x=2</mpd:BaseURL>
  <Period>
    <BaseURL>p1/</BaseURL>
    <AdaptationSet mimeType="video/mp4">
      <SegmentTemplate media = 'chunk-$Number%05d$.m4s?a=1&amp;b=2' initialization="/init/$RepresentationID$.mp4" sourceURL="https://other.example.com/s.mp4">
        <SegmentTimeline>
          <S t="0" d="2000"/>
          <S t="2000" d="2000"/>
        </SegmentTimeline>
      </SegmentTemplate>
      <Representation id="1" bandwidth="1000"/>
    </AdaptationSet>
    <AdaptationSet contentType="AUDIO">
      <mpd:Representation id="a1">
        <BaseURL>audio.mp4</BaseURL>
        <SegmentBase indexRange="600-999"/>
        <![CDATA[<BaseURL>ignored</BaseURL>]]>
      </mpd:Representation>
    </AdaptationSet>
  </Period>
</mpd:MPD>`
	out, live, files, err := rewriteDASH([]byte(in), "https://example.com/m/manifest.mpd")
	if err != nil {
		t.Fatal(err)
	}
	if !live {
		t.Fatal("expected dynamic manifest to be live")
	}
	for _, want := range []string{
		`<!-- <BaseURL>https://evil.example.com/</BaseURL> -->`,
		`<Location>/nsgo-media/https/cdn.example.com/loc.mpd?a=1&amp;b=2</Location>`,
		`<mpd:BaseURL>/nsgo-media/https/cdn.example.com/v/?k=1&amp;x=2</mpd:BaseURL>`,
		`<BaseURL>/nsgo-media/https/cdn.example.com/v/p1/</BaseURL>`,
		`media = 'chunk-$Number%05d$.m4s?a=1&amp;b=2'`,
		`initialization="/nsgo-media/https/cdn.example.com/init/$RepresentationID$.mp4"`,
		`sourceURL="/nsgo-media/https/other.example.com/s.mp4"`,
		`<![CDATA[<BaseURL>ignored</BaseURL>]]>`,
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if len(files) != 1 || files[0].kind != "audio" || files[0].indexEnd != 1000 || files[0].url != "https://cdn.example.com/v/p1/audio.mp4" {
		t.Fatalf("unexpected files: %+v", files)
	}
	if !strings.HasPrefix(string(out[files[0].at:]), "</mpd:Representation>") {
		t.Fatalf("file offset points to %q", out[files[0].at:min(int(files[0].at)+25, len(out))])
	}
	// Malformed XML cases must error.
	for _, bad := range []string{
		"</MPD>",
		"<MPD><BaseURL>x",
		"<MPD><!-- unclosed",
		`<MPD type="unclosed>`,
		"<MPD><Period></MPD>",
		"<MPD><![CDATA[unclosed",
		`<?xml version="1.0"`,
	} {
		if _, _, _, err := rewriteDASH([]byte(bad), "https://example.com/m.mpd"); err == nil {
			t.Errorf("expected error for malformed XML %q", bad)
		}
	}
}

func TestDecryptSourceEdgeCases(t *testing.T) {
	key := []byte("0123456789abcdef")
	iv := []byte("fedcba9876543210")
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	encrypt := func(plain []byte) []byte {
		pad := aes.BlockSize - len(plain)%aes.BlockSize
		padded := make([]byte, len(plain)+pad)
		copy(padded, plain)
		for i := len(plain); i < len(padded); i++ {
			padded[i] = byte(pad)
		}
		ct := make([]byte, len(padded))
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, padded)
		return ct
	}
	// Test multiple plaintext lengths across chunk steps and read buffer sizes.
	for _, plainLen := range []int{0, 1, 15, 16, 17, 31, 32, 1000, 65535, 65536, 65537, 140000} {
		plain := make([]byte, plainLen)
		for i := range plain {
			plain[i] = byte((i*37 + 13) & 0xff)
		}
		ct := encrypt(plain)
		for _, step := range []int{7, 16, 17, 4096, 65536} {
			if plainLen > 1000 && step < 4096 {
				continue
			}
			for _, readSz := range []int{5, 16, 1024, 32768} {
				if plainLen > 1000 && readSz < 1024 {
					continue
				}
				s := &segmentSource{size: int64(len(ct)), bw: new(bandwidth), done: make(chan struct{})}
				s.cond = sync.NewCond(&s.mu)
				go s.download(&chunkedBody{data: ct, step: step}, -1, time.Now())
				ds, err := newDecryptSource(s, key, iv)
				if err != nil {
					t.Fatal(err)
				}
				var got []byte
				buf := make([]byte, readSz)
				for {
					n, err := ds.Read(buf)
					got = append(got, buf[:n]...)
					if err == io.EOF {
						break
					}
					if err != nil {
						t.Fatalf("len=%d step=%d readSz=%d: %v", plainLen, step, readSz, err)
					}
				}
				<-s.done
				if !bytes.Equal(got, plain) {
					t.Fatalf("len=%d step=%d readSz=%d mismatch: got %d want %d", plainLen, step, readSz, len(got), len(plain))
				}
			}
		}
	}
	// Non-block-aligned ciphertext must error.
	seg := &segmentSource{buf: []byte{1, 2, 3, 4, 5}, err: io.EOF}
	seg.cond = sync.NewCond(&seg.mu)
	ds, _ := newDecryptSource(seg, key, iv)
	if _, err := io.ReadAll(ds); err == nil {
		t.Fatal("expected error for non-block-aligned ciphertext")
	}
}

func TestPlainSubtitleEdgeCases(t *testing.T) {
	assCases := []string{
		"",
		"plain text",
		"  spaced text  ",
		`{\an8\pos(640,50)}Hello\NWorld\hwith {\i1}override{\i0} tags`,
		`\{tag}N after tag`,
		`\\N double backslash`,
		`trailing\`,
		`unclosed {tag\Nhere`,
		`escaped \{unclosed`,
		`unknown \x escape`,
		`{\a}{\b}  \n\h  {\c}`,
	}
	refASS := regexp.MustCompile(`\{[^}]*\}`)
	for _, in := range assCases {
		want := strings.TrimSpace(assReplacer.Replace(refASS.ReplaceAllString(in, "")))
		if got := plainASS(in); got != want {
			t.Fatalf("plainASS(%q) = %q, want %q", in, got, want)
		}
	}

	markupCases := []string{
		"",
		"plain text",
		"  x < 5 & y > 3  ",
		`<i>Hello</i> &amp; <b>World</b> &lt;test&gt; &nbsp; &lrm;&rlm;line`,
		`&a<i>mp; nested tag inside entity`,
		`</unclosed tag &amp;`,
		`<b>ok</b><unclosed`,
		`<c.red>colored</c> &unknown; &amp`,
		`<b><i>nested</i></b>`,
	}
	refHTML := regexp.MustCompile(`</?[a-zA-Z][^>]*>`)
	for _, in := range markupCases {
		want := strings.TrimSpace(markupReplacer.Replace(refHTML.ReplaceAllString(in, "")))
		if got := plainMarkup(in); got != want {
			t.Fatalf("plainMarkup(%q) = %q, want %q", in, got, want)
		}
	}

	nlCases := []string{
		"no cr here\nline2",
		"a\r\nb\r\n",
		"a\rb\rc",
		"\r\r\n\r",
		"trailing\r",
	}
	for _, in := range nlCases {
		want := strings.ReplaceAll(strings.ReplaceAll(in, "\r\n", "\n"), "\r", "\n")
		if got := normalizeNewlines(in); got != want {
			t.Fatalf("normalizeNewlines(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAlignSegmentsParity(t *testing.T) {
	refAlign := func(xs []*indexedFile) {
		starts := make([]time.Duration, 0, len(xs[0].segments))
		for _, s := range xs[0].segments {
			starts = append(starts, s.start)
		}
		end := xs[0].end
		for i, x := range xs {
			end = max(end, x.end)
			shared := starts[:0]
			for j, at := range starts {
				s := x.segments[x.nearest(at)].start
				switch {
				case j == 0:
					s = x.segments[0].start
				case i == 0 && at-shared[len(shared)-1] < minSegment, (s - at).Abs() > startDrift:
					continue
				}
				shared = append(shared, max(at, s))
			}
			starts = shared
		}
		for _, x := range xs {
			joined := make([]fileSegment, 0, len(starts))
			for j, at := range starts {
				s := x.segments[0]
				if j > 0 {
					s = x.segments[x.nearest(at)]
					joined[j-1].end = s.off
				}
				joined = append(joined, fileSegment{s.off, x.segments[len(x.segments)-1].end, at})
			}
			x.segments, x.end = joined, end
		}
	}
	ms := time.Millisecond
	mk := func() []*indexedFile {
		return []*indexedFile{
			{end: 12050 * ms, segments: []fileSegment{
				{0, 100, 0}, {100, 200, 300 * ms}, {200, 300, 2000 * ms}, {300, 400, 4000 * ms},
				{400, 500, 6000 * ms}, {500, 600, 6000 * ms}, {600, 700, 10000 * ms},
			}},
			{end: 12000 * ms, segments: []fileSegment{
				{0, 150, 40 * ms}, {150, 300, 1980 * ms}, {300, 450, 4050 * ms},
				{450, 600, 5990 * ms}, {600, 750, 8000 * ms}, {750, 900, 10060 * ms},
			}},
			{end: 12100 * ms, segments: []fileSegment{
				{0, 80, 20 * ms}, {80, 160, 2020 * ms}, {160, 240, 4010 * ms},
				{240, 320, 6020 * ms}, {320, 400, 10010 * ms},
			}},
		}
	}
	got, want := mk(), mk()
	alignSegments(got)
	refAlign(want)
	for i := range got {
		if got[i].end != want[i].end || !slices.Equal(got[i].segments, want[i].segments) {
			t.Fatalf("file %d mismatch:\ngot  %+v (end=%v)\nwant %+v (end=%v)", i, got[i].segments, got[i].end, want[i].segments, want[i].end)
		}
	}
}

func TestAudioRingFillIECSilentParity(t *testing.T) {
	iec := audioout.IEC{Codec: "ac3", SampleRate: 48000, Channels: 6}
	pause := pauseUnit(&iec)
	r := newAudioRing(1)
	r.reset(iec.CarrierRate(), iec.CarrierChannels(), &iec)
	r.setMuted(true)
	r.start(0)
	burst := make([]byte, 6144)
	perFrame := float64(time.Second) / float64(iec.CarrierRate())
	r.push(1, chunk{data: burst, pts: 0, perFrame: perFrame})
	// Read with non-power-of-two chunk sizes to exercise non-zero off phases.
	var got []byte
	for _, sz := range []int{20, 100, 1500, 4524} {
		dst := make([]byte, sz)
		r.fillIEC(dst)
		got = append(got, dst...)
	}
	want := make([]byte, len(got))
	for i := range want {
		want[i] = pause[i%len(pause)]
	}
	if !bytes.Equal(got, want) {
		t.Fatal("fillIEC silent output mismatch")
	}
}
