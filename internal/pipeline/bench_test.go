package pipeline

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/audioout"
	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

func BenchmarkPacketQueuePutGet(b *testing.B) {
	q := newPacketQueue(ffmpeg.Rational{Num: 1, Den: 90000}, nil)
	defer q.close()
	// Pre-fill 16 items so the queue operates at steady depth like demux/decode.
	for range 16 {
		q.put(item{gen: 1})
	}
	b.ReportAllocs()
	for b.Loop() {
		q.put(item{gen: 1})
		if _, ok := q.get(); !ok {
			b.Fatal("closed")
		}
	}
}

func BenchmarkAudioRingFill(b *testing.B) {
	const framesPerChunk = 1024
	const ch = 2
	samples := make([]float32, framesPerChunk*ch)
	for i := range samples {
		samples[i] = float32(i%100) * 0.005
	}
	dst := make([]float32, framesPerChunk*ch)
	perFrame := float64(time.Second) / 48000

	for _, tc := range []struct {
		name string
		vol  float64
	}{
		{"UnityGain", 1.0},
		{"ScaledGain", 0.5},
		{"MutedGain", 0.0},
	} {
		b.Run(tc.name, func(b *testing.B) {
			r := newAudioRing(1)
			r.setFormat(48000, ch)
			r.setVolume(tc.vol)
			r.start(0)
			var pts time.Duration
			for range 4 {
				r.push(1, chunk{samples: samples, pts: pts, perFrame: perFrame})
				pts += time.Duration(float64(framesPerChunk) * perFrame)
			}
			b.SetBytes(int64(len(dst) * 4))
			b.ReportAllocs()
			for b.Loop() {
				r.push(1, chunk{samples: samples, pts: pts, perFrame: perFrame})
				r.fill(dst)
				_ = r.position(r.written)
				pts += time.Duration(float64(framesPerChunk) * perFrame)
			}
		})
	}
}

func BenchmarkAudioRingFillIECSilent(b *testing.B) {
	r := newAudioRing(1)
	iec := audioout.IEC{Codec: "ac3", SampleRate: 48000, Channels: 6}
	r.reset(iec.CarrierRate(), iec.CarrierChannels(), &iec)
	r.setMuted(true)
	r.start(0)
	burst := make([]byte, 6144)
	dst := make([]byte, 6144)
	perFrame := float64(time.Second) / float64(iec.CarrierRate())
	var pts time.Duration
	b.SetBytes(int64(len(dst)))
	b.ReportAllocs()
	for b.Loop() {
		r.push(1, chunk{data: burst, pts: pts, perFrame: perFrame})
		r.fillIEC(dst)
		_ = r.position(r.written)
		pts += 32 * time.Millisecond
	}
}

func BenchmarkRotate1080p(b *testing.B) {
	const w, h = 1920, 1080
	src := make([]byte, w*h*4)
	dst := make([]byte, w*h*4)
	for _, tc := range []struct {
		name string
		deg  int
	}{{"deg90", 90}, {"deg180", 180}, {"deg270", 270}} {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(src)))
			b.ReportAllocs()
			for b.Loop() {
				rotate(dst, src, w, h, tc.deg)
			}
		})
	}
}

func BenchmarkCueStoreAt(b *testing.B) {
	var cs cueStore
	cues := make([]Cue, 2000)
	for i := range cues {
		start := time.Duration(i*3) * time.Second
		cues[i] = Cue{Start: start, End: start + 2500*time.Millisecond, Text: "subtitle line"}
	}
	cs.set(0, cues)
	// Query near the end of a 2-hour movie (60 Hz tick path).
	queryTime := time.Duration(1850*3)*time.Second + time.Second
	b.ReportAllocs()
	for b.Loop() {
		got := cs.at(0, queryTime, 0)
		if len(got) != 1 {
			b.Fatalf("got %d cues", len(got))
		}
	}
}

func BenchmarkPlainSubtitles(b *testing.B) {
	b.Run("plainASS", func(b *testing.B) {
		in := `{\an8\pos(640,50)}Hello\NWorld\hwith {\i1}override{\i0} tags`
		b.ReportAllocs()
		for b.Loop() {
			_ = plainASS(in)
		}
	})
	b.Run("plainMarkup", func(b *testing.B) {
		in := `<i>Hello</i> &amp; <b>World</b> &lt;test&gt; &nbsp; line`
		b.ReportAllocs()
		for b.Loop() {
			_ = plainMarkup(in)
		}
	})
}

func BenchmarkDecryptSourceRead(b *testing.B) {
	key := make([]byte, 16)
	iv := make([]byte, 16)
	for i := range key {
		key[i] = byte(i + 1)
		iv[i] = byte(16 - i)
	}
	// 256 KiB plaintext + 16 bytes PKCS#7 padding.
	const plainLen = 256 << 10
	plain := make([]byte, plainLen+aes.BlockSize)
	for i := range plainLen {
		plain[i] = byte(i)
	}
	for i := plainLen; i < len(plain); i++ {
		plain[i] = aes.BlockSize
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		b.Fatal(err)
	}
	ct := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, plain)

	out := make([]byte, 32<<10)
	b.SetBytes(int64(plainLen))
	b.ReportAllocs()
	for b.Loop() {
		seg := &segmentSource{buf: ct, err: io.EOF}
		seg.cond = sync.NewCond(&seg.mu)
		ds, err := newDecryptSource(seg, key, iv)
		if err != nil {
			b.Fatal(err)
		}
		total := 0
		for {
			n, err := ds.Read(out)
			total += n
			if err == io.EOF {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
		}
		if total != plainLen {
			b.Fatalf("read %d bytes, want %d", total, plainLen)
		}
	}
}

func makeSampleSRT(n int) string {
	var b strings.Builder
	b.Grow(n * 80)
	for i := range n {
		sec := i * 3
		h, m, s := sec/3600, (sec%3600)/60, sec%60
		sec2 := sec + 2
		h2, m2, s2 := sec2/3600, (sec2%3600)/60, sec2%60
		fmt.Fprintf(&b, "%d\n%02d:%02d:%02d,120 --> %02d:%02d:%02d,850\n<i>Line %d</i> &amp; second part\nSecond row %d\n\n",
			i+1, h, m, s, h2, m2, s2, i, i)
	}
	return b.String()
}

func makeSampleASS(n int) string {
	var b strings.Builder
	b.Grow(n * 110)
	b.WriteString("[Script Info]\nTitle: Bench\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n")
	for i := range n {
		sec := i * 3
		h, m, s := sec/3600, (sec%3600)/60, sec%60
		sec2 := sec + 2
		h2, m2, s2 := sec2/3600, (sec2%3600)/60, sec2%60
		fmt.Fprintf(&b, "Dialogue: 0,%d:%02d:%02d.12,%d:%02d:%02d.85,Default,,0,0,0,,{\\an8}Line %d\\Nwith, comma %d\n",
			h, m, s, h2, m2, s2, i, i)
	}
	return b.String()
}

func BenchmarkSubtitleParsing(b *testing.B) {
	srt := makeSampleSRT(1500)
	vtt := "WEBVTT\n\n" + strings.ReplaceAll(srt, ",", ".")
	ass := makeSampleASS(1500)

	b.Run("parseSRT_1500", func(b *testing.B) {
		b.SetBytes(int64(len(srt)))
		b.ReportAllocs()
		for b.Loop() {
			cues, err := parseSRT(srt)
			if err != nil || len(cues) != 1500 {
				b.Fatalf("got %d, %v", len(cues), err)
			}
		}
	})
	b.Run("parseVTT_1500", func(b *testing.B) {
		b.SetBytes(int64(len(vtt)))
		b.ReportAllocs()
		for b.Loop() {
			cues, err := parseVTT(vtt)
			if err != nil || len(cues) != 1500 {
				b.Fatalf("got %d, %v", len(cues), err)
			}
		}
	})
	b.Run("parseASS_1500", func(b *testing.B) {
		b.SetBytes(int64(len(ass)))
		b.ReportAllocs()
		for b.Loop() {
			cues, err := parseASS(ass)
			if err != nil || len(cues) != 1500 {
				b.Fatalf("got %d, %v", len(cues), err)
			}
		}
	})
	b.Run("assText", func(b *testing.B) {
		line := `12,0,Default,Speaker,0,0,0,,{\an8\pos(640,50)}Hello\NWorld, friend`
		b.ReportAllocs()
		for b.Loop() {
			if got := assText(line, 9); got == "" {
				b.Fatal("empty")
			}
		}
	})
}

func BenchmarkRewriteHLS(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-KEY:METHOD=AES-128,URI=\"../keys/k.bin\",IV=0x01\n")
	for i := range 1000 {
		fmt.Fprintf(&sb, "#EXTINF:4.000,\nseg_%05d.ts\n", i)
	}
	sb.WriteString("#EXT-X-ENDLIST\n")
	data := []byte(sb.String())
	from := "https://cdn.example.com/hls/live/stream/index.m3u8"
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		out, live := rewriteHLS(data, from)
		if live || len(out) == 0 {
			b.Fatalf("unexpected live=%v len=%d", live, len(out))
		}
	}
}

func BenchmarkRewriteDASH(b *testing.B) {
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static"><BaseURL>https://cdn.example.com/v/</BaseURL><Period><AdaptationSet mimeType="video/mp4"><SegmentTemplate timescale="1000" media="chunk-$Number%05d$.m4s" initialization="/init/$RepresentationID$.mp4"><SegmentTimeline>`)
	for i := range 1000 {
		fmt.Fprintf(&sb, `<S t="%d" d="2000"/>`, i*2000)
	}
	sb.WriteString(`</SegmentTimeline></SegmentTemplate><Representation id="1" bandwidth="4000000"/><Representation id="2" bandwidth="8000000"/></AdaptationSet></Period></MPD>`)
	data := []byte(sb.String())
	from := "https://example.com/m/manifest.mpd"
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		out, _, _, err := rewriteDASH(data, from)
		if err != nil || len(out) == 0 {
			b.Fatalf("err=%v len=%d", err, len(out))
		}
	}
}

func BenchmarkDASHIndex(b *testing.B) {
	b.Run("parseWebMIndex_1000", func(b *testing.B) {
		el := func(id string, data ...string) string {
			d := strings.Join(data, "")
			if len(d) < 127 {
				return id + string([]byte{0x80 | byte(len(d))}) + d
			}
			return id + string([]byte{0x40 | byte(len(d)>>8), byte(len(d))}) + d
		}
		var cues strings.Builder
		for i := range 1000 {
			t := uint32(i * 2000)
			pos := uint32(0x10000 + i*4096)
			var tb, pb [4]byte
			binary.BigEndian.PutUint32(tb[:], t)
			binary.BigEndian.PutUint32(pb[:], pos)
			cues.WriteString(el("\xbb", el("\xb3", string(tb[:])), el("\xb7", el("\xf7", "\x01"), el("\xf1", string(pb[:])))))
		}
		cuesBytes := cues.String()
		cuesHdr := "\x1c\x53\xbb\x6b" + string([]byte{0x20 | byte(len(cuesBytes)>>16), byte(len(cuesBytes) >> 8), byte(len(cuesBytes))})
		start := el("\x1a\x45\xdf\xa3", "") + "\x18\x53\x80\x67\x01\xff\xff\xff\xff\xff\xff\xff"
		info := el("\x15\x49\xa9\x66", el("\x2a\xd7\xb1", "\x0f\x42\x40"), el("\x44\x89", "\x45\xbb\x80\x00"))
		head := []byte(start + info + cuesHdr + cuesBytes)
		totalSize := int64(len(head)) + 1000*4096 + 0x20000
		b.SetBytes(int64(len(head)))
		b.ReportAllocs()
		for b.Loop() {
			x, _ := parseWebMIndex(head, totalSize)
			if x == nil || len(x.segments) != 1000 {
				b.Fatalf("got %v", x)
			}
		}
	})

	b.Run("parseMP4Index_writeTemplate_1000", func(b *testing.B) {
		const n = 1000
		const keyed = 1 << 31
		sidx := binary.BigEndian.AppendUint32(nil, uint32(32+12*n))
		sidx = append(sidx, "sidx\x00\x00\x00\x00\x00\x00\x00\x01"...)
		for _, v := range []uint32{1000, 0, 0, n} {
			sidx = binary.BigEndian.AppendUint32(sidx, v)
		}
		for range n {
			sidx = binary.BigEndian.AppendUint32(sidx, 4096)
			sidx = binary.BigEndian.AppendUint32(sidx, 2000)
			sidx = binary.BigEndian.AppendUint32(sidx, keyed)
		}
		head := append([]byte("\x00\x00\x00\x08ftyp\x00\x00\x00\x08moov"), sidx...)
		b.SetBytes(int64(len(head)))
		b.ReportAllocs()
		var buf bytes.Buffer
		for b.Loop() {
			x, _ := parseMP4Index(head, 0)
			if x == nil || len(x.segments) != n {
				b.Fatalf("got %v", x)
			}
			buf.Reset()
			x.writeTemplate(&buf, 0)
		}
	})

	b.Run("alignSegments_3x1000", func(b *testing.B) {
		const n = 1000
		makeFiles := func() []*indexedFile {
			out := make([]*indexedFile, 3)
			for f := range 3 {
				segs := make([]fileSegment, n)
				drift := time.Duration(f*20) * time.Millisecond
				for i := range n {
					segs[i] = fileSegment{
						off:   int64(i * 4096),
						end:   int64((i + 1) * 4096),
						start: time.Duration(i*2)*time.Second + drift,
					}
				}
				out[f] = &indexedFile{segments: segs, end: time.Duration(n*2)*time.Second + drift}
			}
			return out
		}
		b.ReportAllocs()
		for b.Loop() {
			alignSegments(makeFiles())
		}
	})
}

func BenchmarkNormalizeNewlines(b *testing.B) {
	in := strings.ReplaceAll(makeSampleSRT(1500), "\n", "\r\n")
	b.SetBytes(int64(len(in)))
	b.ReportAllocs()
	for b.Loop() {
		out := normalizeNewlines(in)
		if len(out) == 0 {
			b.Fatal("empty")
		}
	}
}

type chunkedBody struct {
	data []byte
	pos  int
	step int
}

func (c *chunkedBody) Read(p []byte) (int, error) {
	if c.pos >= len(c.data) {
		return 0, io.EOF
	}
	n := min(len(p), c.step, len(c.data)-c.pos)
	copy(p[:n], c.data[c.pos:c.pos+n])
	c.pos += n
	return n, nil
}

func (c *chunkedBody) Close() error { return nil }

func BenchmarkSegmentSourceStream(b *testing.B) {
	payload := make([]byte, 4<<20)
	for i := range payload {
		payload[i] = byte(i)
	}
	readBuf := make([]byte, 32<<10)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		s := &segmentSource{
			size: int64(len(payload)),
			bw:   new(bandwidth),
			done: make(chan struct{}),
		}
		s.cond = sync.NewCond(&s.mu)
		go s.download(&chunkedBody{data: payload, step: 64 << 10}, -1, time.Now())
		total := 0
		for {
			n, err := s.Read(readBuf)
			total += n
			if err == io.EOF {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
		}
		<-s.done
		if total != len(payload) {
			b.Fatalf("read %d, want %d", total, len(payload))
		}
	}
}
