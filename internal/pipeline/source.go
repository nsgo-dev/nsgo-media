package pipeline

import (
	"maps"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// Source is what a pipeline reads: a file path or an HTTP(S) URL, the
// headers every HTTP request for it sends, and the client they go
// through, nil for the default one.
type Source struct {
	Location string
	Header   http.Header
	Client   *http.Client
}

// input is one opened source and its demuxer's state. The first input is
// the main source; an external audio source is a second one, which feeds
// only the audio queue.
type input struct {
	in        *ffmpeg.Input
	http      *httpSource
	interrupt atomic.Bool
	base      int // the track ID of its first stream

	// Under the pipeline's lock.
	seekReq  *seekRequest
	eof      bool
	hold     bool          // a history fill finished, or needs no sound
	buffered time.Duration // the latest timestamp demuxed

	// The demuxer's own, for prepareDASH: a read ended or failed since
	// the streams last started, and the tracks it last read for.
	broken       bool
	video, audio int
}

// open opens src as an input of p, which Close interrupts and frees.
func (p *Pipeline) open(src Source, base int) (*input, error) {
	d := &input{base: base, video: -1, audio: -1}
	p.mu.Lock()
	p.inputs = append(p.inputs, d)
	p.mu.Unlock()
	if p.closing.Load() {
		return nil, errClosed
	}
	var source ffmpeg.Source
	var opts ffmpeg.InputOptions
	name := src.Location
	if isURL(src.Location) {
		client := clientFor(src.Client)
		h, err := newHTTPSource(p.ctx, client, src.Location, src.Header)
		if err != nil {
			if p.closing.Load() {
				return nil, errClosed
			}
			return nil, err
		}
		if kind := manifestKind(h.finalURL, h.contentType); kind != "" && base == 0 {
			// An HLS or DASH manifest: its demuxer opens the rest in Go.
			a := newAdaptiveStream(p.ctx, client, kind, src.Header)
			m, err := a.manifest(h, h.finalURL)
			h.Close()
			if err != nil {
				return nil, err
			}
			p.adaptive = a
			source, name = m, mapURL(h.finalURL)
			opts = ffmpeg.InputOptions{Format: kind, Options: maps.Clone(demuxerOptions[kind]), Open: a.open}
		} else {
			d.http, source = h, h
		}
		if src.Client != nil {
			// What a demuxer opens by itself would go around the client,
			// where the FFmpeg loaded has network protocols: allow none.
			if opts.Options == nil {
				opts.Options = map[string]string{}
			}
			opts.Options["protocol_whitelist"] = "none"
		}
	}
	in, err := ffmpeg.OpenInput(name, source, &d.interrupt, opts)
	if err != nil {
		if p.closing.Load() {
			return nil, errClosed
		}
		return nil, err
	}
	d.in = in
	return d, nil
}

// stream is the stream of the track id and the input holding it.
func (p *Pipeline) stream(id int) (*input, *ffmpeg.Stream) {
	for i := len(p.inputs) - 1; i >= 0; i-- {
		d := p.inputs[i]
		if d.in == nil || id < d.base {
			continue
		}
		if s := d.in.Format.Streams(); id-d.base < len(s) {
			return d, s[id-d.base]
		}
		return nil, nil
	}
	return nil, nil
}

// audioInput is the input the audio queue reads from: the one holding
// the audio track, or the main one without audio. It is called with p.mu
// held.
func (p *Pipeline) audioInput() *input {
	if p.audioStream >= 0 {
		if d, _ := p.stream(p.audioStream); d != nil {
			return d
		}
	}
	return p.inputs[0]
}

// feeds reports d reading for a stream being decoded. It is called with
// p.mu held.
func (p *Pipeline) feeds(d *input) bool {
	return d == p.inputs[0] && p.videoStream >= 0 || d == p.audioInput()
}

// demuxEOF reports every input being read having reached its end. It is
// called with p.mu held.
func (p *Pipeline) demuxEOF() bool {
	for _, d := range p.inputs {
		if p.feeds(d) && !d.eof {
			return false
		}
	}
	return true
}

// requestSeek has every input seek for req, and stops any read blocking.
// It is called with p.mu held.
func (p *Pipeline) requestSeek(req *seekRequest) {
	for _, d := range p.inputs {
		d.seekReq = req
		d.eof, d.hold, d.buffered = false, false, req.target
		d.interrupt.Store(true)
	}
	p.cond.Broadcast()
}
