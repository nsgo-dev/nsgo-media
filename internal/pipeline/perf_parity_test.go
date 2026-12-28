package pipeline

import (
	"bytes"
	"encoding/binary"
	"io"
	"regexp"
	"sync"
	"testing"
	"time"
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
	dims := [][2]int{{1, 1}, {3, 5}, {32, 32}, {33, 65}, {67, 53}, {160, 90}}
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
