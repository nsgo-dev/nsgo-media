package pipeline

import (
	"cmp"
	"errors"
	"image"
	"math"
	"time"
	"unsafe"

	"github.com/nsgo-dev/nsgo-media/internal/audioout"
	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// decodeVideo decodes the video queue, of track stream, into RGBA frames
// for the presenter, or frames on the GPU when the views import them.
func (p *Pipeline) decodeVideo(dec *ffmpeg.Decoder, stream int) {
	defer p.wg.Done()
	defer func() {
		if dec != nil {
			dec.Close()
		}
	}()
	if dec == nil {
		return
	}
	frame := ffmpeg.NewFrame()
	defer frame.Free()
	var scaler, planar ffmpeg.Scaler
	defer scaler.Close()
	defer planar.Close()
	gen := p.genA.Load()
	vdrop := time.Duration(-1)
	var back *backFill
	backDone := false
	failures := 0

	// take moves the decoded picture into a frame of its own, in memory.
	take := func() (*ffmpeg.Frame, error) {
		src := p.pool.getFF()
		if frame.Hardware() {
			err := frame.TransferTo(src)
			frame.Unref()
			if err != nil {
				p.pool.putFF(src)
				return nil, errHardware
			}
			return src, nil
		}
		frame.MoveTo(src)
		return src, nil
	}

	// fill keeps a frame of a history fill, ending it at the shown frame.
	fill := func(pts time.Duration) error {
		if backDone || pts < back.from {
			frame.Unref()
			return nil
		}
		if pts <= back.end {
			src, err := take()
			if err != nil {
				return err
			}
			if !p.hist.push(back.id, pts, src) {
				p.pool.putFF(src)
			}
		} else {
			frame.Unref()
		}
		if pts >= back.end {
			p.endFill(back, gen)
			backDone = true
		}
		return nil
	}

	// receive converts and queues each frame the decoder has ready.
	receive := func() error {
		for {
			err := dec.Receive(frame)
			if ffmpeg.IsAgain(err) || ffmpeg.IsEOF(err) {
				return nil
			}
			if err != nil {
				return err
			}
			ts := frame.BestEffortTimestamp()
			if ts == ffmpeg.NoPTS {
				ts = frame.PTS()
			}
			pts := p.vp.Load().tb.Duration(ts)
			if fail := p.opts.failHardware; fail != nil && dec.HWDevice != "" {
				if err := fail(pts); err != nil {
					frame.Unref()
					return err
				}
			}
			if back != nil {
				if err := fill(pts); err != nil {
					return err
				}
				continue
			}
			if vdrop >= 0 && pts < vdrop || p.audioOnly.Load() {
				frame.Unref()
				continue
			}
			if out, ok := p.toGPU(frame, dec.HWDevice, pts, gen); ok {
				if out == nil {
					return nil // closed, or a seek made the frame stale
				}
				failures = 0
				p.frames.push(out)
				continue
			}
			src, err := take()
			if err != nil {
				return err
			}
			if out, ok := p.toUpload(&planar, src, pts, gen); ok {
				if out == nil {
					return nil // closed, or a seek made the frame stale
				}
				failures = 0
				p.frames.push(out)
				continue
			}
			out := p.convert(&scaler, src, pts, gen)
			if out == nil {
				p.pool.putFF(src)
				return nil // closed, or a seek made the frame stale
			}
			out.src = src
			failures = 0
			p.frames.push(out)
		}
	}

	for {
		it, ok := p.vq.get()
		if !ok {
			return
		}
		if it.flush {
			// Another variant plays from the seek on.
			if p.reopenVideo.Swap(false) {
				if d, err := p.openVideoDecoder(dec.HWDevice != ""); err == nil {
					dec.Close()
					dec, stream = d, p.video()
					scaler.Close()
					scaler = ffmpeg.Scaler{}
				}
			}
			dec.Flush()
			gen, vdrop, back, backDone = it.gen, it.vdrop, it.back, false
			continue
		}
		// A packet of a track the decoder is not for came in as the
		// variant changed.
		if it.gen != gen || backDone || it.pkt != nil && it.pkt.StreamIndex() != stream {
			p.pkts.put(it.pkt)
			continue
		}
		// Nothing shows the picture: its packets go undecoded until a seek
		// starts it again.
		if it.pkt != nil && back == nil && p.audioOnly.Load() {
			p.pkts.put(it.pkt)
			continue
		}
		var err error
		if it.eof {
			// Draining gives the frames held back for reordering.
			if err = dec.Send(nil); err == nil {
				err = receive()
			}
			dec.Flush()
		} else {
			err = dec.Send(it.pkt)
			if ffmpeg.IsAgain(err) {
				err = nil
			}
			if err == nil || errors.Is(err, ffmpeg.ErrInvalidData) {
				err = receive()
			}
			p.pkts.put(it.pkt)
		}
		failed := err != nil && !errors.Is(err, ffmpeg.ErrInvalidData)
		// A hardware decoder that fails gives way to software decoding,
		// which starts at the keyframe the presenter seeks to.
		if failed && dec.HWDevice != "" && (errors.Is(err, errHardware) || failures > 2) {
			if sw, serr := p.openVideoDecoder(false); serr == nil {
				dec.Close()
				dec = sw
				p.fellBack.Store(gen)
				gen = 0
				p.emit(Event{Kind: EventHardware, Device: ""})
				continue
			}
		}
		if failed {
			failures++
		}
		if it.eof && back == nil {
			p.frames.setEOF(gen)
		} else if it.eof && !backDone {
			p.endFill(back, gen)
			backDone = true
		}
	}
}

// endFill ends a history fill and stops the demuxers reading for it.
func (p *Pipeline) endFill(back *backFill, gen uint64) {
	p.hist.finish(back.id)
	p.mu.Lock()
	if p.gen == gen {
		for _, d := range p.inputs {
			d.hold = true
		}
	}
	p.mu.Unlock()
}

var errHardware = errors.New("pipeline: hardware frame transfer failed")

func (p *Pipeline) frameDuration() time.Duration { return p.frameDurationOf(p.video()) }

func (p *Pipeline) frameDurationOf(id int) time.Duration {
	if fr := p.track(id).FrameRate; fr > 0 {
		return time.Duration(float64(time.Second) / fr)
	}
	return 40 * time.Millisecond
}

// convert scales and rotates a decoded picture into a pool frame, at the
// output size: the displayed size, shrunk to cover the view's.
func (p *Pipeline) convert(s *ffmpeg.Scaler, f *ffmpeg.Frame, pts time.Duration, gen uint64) *Frame {
	ow, oh := p.outputSize(f.Width(), f.Height())
	rot := p.vp.Load().rot
	// The converter writes the unrotated picture.
	cw, ch := turned(ow, oh, rot)
	stale := func() bool { return p.genA.Load() != gen || p.stopped() }
	out := p.pool.get(ow, oh, stale)
	if out == nil {
		return nil
	}
	if stale() {
		p.pool.put(out)
		return nil
	}
	dst := out
	if rot != 0 {
		if dst = p.pool.get(cw, ch, stale); dst == nil {
			p.pool.put(out)
			return nil
		}
	}
	if err := s.Scale(f, dst.mem, cw*4, cw, ch); err != nil {
		p.pool.put(out)
		if dst != out {
			p.pool.put(dst)
		}
		return nil
	}
	if rot != 0 {
		rotate(out.Image.Pix, dst.Image.Pix, cw, ch, rot)
		p.pool.put(dst)
	}
	out.PTS, out.gen = pts, gen
	return out
}

// displayed is the shape a w×h picture shows at: its pixels' aspect
// ratio, then its rotation.
func (p *Pipeline) displayed(w, h int) (dw, dh float64) {
	vp := p.vp.Load()
	dw, dh = float64(w)*vp.sar, float64(h)
	if vp.sar <= 0 {
		dw = float64(w)
	}
	if vp.rot == 90 || vp.rot == 270 {
		dw, dh = dh, dw
	}
	return dw, dh
}

// outputSize is the size a w×h picture converts to for display: its
// displayed size, shrunk to cover the largest view.
func (p *Pipeline) outputSize(w, h int) (ow, oh int) {
	dw, dh := p.displayed(w, h)
	p.mu.Lock()
	vw, vh := p.outW, p.outH
	p.mu.Unlock()
	scale := 1.0
	if vw > 0 && vh > 0 {
		scale = math.Min(1, math.Max(float64(vw)/dw, float64(vh)/dh))
	}
	return max(int(math.Round(dw*scale)), 2), max(int(math.Round(dh*scale)), 2)
}

// turned is a w×h picture's size before a rotation by deg.
func turned(w, h, deg int) (int, int) {
	if deg == 90 || deg == 270 {
		return h, w
	}
	return w, h
}

// paint converts f to RGBA of ow×oh, rotated, in memory from
// ffmpeg.Alloc the caller frees.
func (p *Pipeline) paint(s *ffmpeg.Scaler, f *ffmpeg.Frame, ow, oh int) (unsafe.Pointer, error) {
	rot := p.vp.Load().rot
	cw, ch := turned(ow, oh, rot)
	out := ffmpeg.Alloc(ow * oh * 4)
	if out == nil {
		return nil, errNoMemory
	}
	dst := out
	if rot != 0 {
		if dst = ffmpeg.Alloc(cw * ch * 4); dst == nil {
			ffmpeg.Free(out)
			return nil, errNoMemory
		}
		defer ffmpeg.Free(dst)
	}
	if err := s.Scale(f, dst, cw*4, cw, ch); err != nil {
		ffmpeg.Free(out)
		return nil, err
	}
	if rot != 0 {
		rotate(unsafe.Slice((*byte)(out), ow*oh*4), unsafe.Slice((*byte)(dst), cw*ch*4), cw, ch, rot)
	}
	return out, nil
}

var errNoMemory = errors.New("pipeline: out of memory")

// newLooseFrame makes a frame outside the pool of mem, w×h RGBA.
func newLooseFrame(mem unsafe.Pointer, w, h int) *Frame {
	size := w * h * 4
	return &Frame{mem: mem, size: size, loose: true, Image: &image.RGBA{
		Pix: unsafe.Slice((*byte)(mem), size), Stride: w * 4, Rect: image.Rect(0, 0, w, h),
	}}
}

// rotate turns src, w×h RGBA, clockwise by deg into dst.
func rotate(dst, src []byte, w, h, deg int) {
	if w <= 0 || h <= 0 {
		return
	}
	n := w * h
	d := u32(dst)[:n]
	s := u32(src)[:n]
	const tileX = 32
	switch deg {
	case 90: // dst is h×w; src (x, y) goes to (h-1-y, x)
		h8 := h &^ 7
		for x0 := 0; x0 < w; x0 += tileX {
			xEnd := min(x0+tileX, w)
			tw := xEnd - x0
			for y := h - 1; y >= h8; y-- {
				row := s[y*w+x0 : y*w+xEnd]
				dy := h - 1 - y
				for dx, v := range row {
					d[(x0+dx)*h+dy] = v
				}
			}
			for y := h8 - 8; y >= 0; y -= 8 {
				s0 := s[y*w+x0 : y*w+xEnd]
				s1 := s[(y+1)*w+x0 : (y+1)*w+xEnd]
				s2 := s[(y+2)*w+x0 : (y+2)*w+xEnd]
				s3 := s[(y+3)*w+x0 : (y+3)*w+xEnd]
				s4 := s[(y+4)*w+x0 : (y+4)*w+xEnd]
				s5 := s[(y+5)*w+x0 : (y+5)*w+xEnd]
				s6 := s[(y+6)*w+x0 : (y+6)*w+xEnd]
				s7 := s[(y+7)*w+x0 : (y+7)*w+xEnd]
				_ = s7[tw-1]
				base := h - y - 8
				for dx := range tw {
					drow := d[(x0+dx)*h+base : (x0+dx)*h+base+8]
					drow[7] = s0[dx]
					drow[6] = s1[dx]
					drow[5] = s2[dx]
					drow[4] = s3[dx]
					drow[3] = s4[dx]
					drow[2] = s5[dx]
					drow[1] = s6[dx]
					drow[0] = s7[dx]
				}
			}
		}
	case 180:
		_ = d[n-1]
		_ = s[n-1]
		i := 0
		for ; i+7 < n; i += 8 {
			j := n - 1 - i
			d[j] = s[i]
			d[j-1] = s[i+1]
			d[j-2] = s[i+2]
			d[j-3] = s[i+3]
			d[j-4] = s[i+4]
			d[j-5] = s[i+5]
			d[j-6] = s[i+6]
			d[j-7] = s[i+7]
		}
		for ; i < n; i++ {
			d[n-1-i] = s[i]
		}
	case 270: // dst is h×w; src (x, y) goes to (y, w-1-x)
		h8 := h &^ 7
		for x0 := 0; x0 < w; x0 += tileX {
			xEnd := min(x0+tileX, w)
			tw := xEnd - x0
			for y := 0; y < h8; y += 8 {
				s0 := s[y*w+x0 : y*w+xEnd]
				s1 := s[(y+1)*w+x0 : (y+1)*w+xEnd]
				s2 := s[(y+2)*w+x0 : (y+2)*w+xEnd]
				s3 := s[(y+3)*w+x0 : (y+3)*w+xEnd]
				s4 := s[(y+4)*w+x0 : (y+4)*w+xEnd]
				s5 := s[(y+5)*w+x0 : (y+5)*w+xEnd]
				s6 := s[(y+6)*w+x0 : (y+6)*w+xEnd]
				s7 := s[(y+7)*w+x0 : (y+7)*w+xEnd]
				_ = s7[tw-1]
				for dx := range tw {
					drow := d[(w-1-(x0+dx))*h+y : (w-1-(x0+dx))*h+y+8]
					drow[0] = s0[dx]
					drow[1] = s1[dx]
					drow[2] = s2[dx]
					drow[3] = s3[dx]
					drow[4] = s4[dx]
					drow[5] = s5[dx]
					drow[6] = s6[dx]
					drow[7] = s7[dx]
				}
			}
			for y := h8; y < h; y++ {
				row := s[y*w+x0 : y*w+xEnd]
				for dx, v := range row {
					d[(w-1-(x0+dx))*h+y] = v
				}
			}
		}
	}
}

func u32(b []byte) []uint32 {
	return unsafe.Slice((*uint32)(unsafe.Pointer(unsafe.SliceData(b))), len(b)/4)
}

// decodeAudio decodes the audio queue, at first of track, into device
// samples for the ring, or wraps its packets in IEC 61937 bursts when they
// pass through. How a track plays is decided at its first packet, after it
// opened or was chosen again, and the device changes to play it so.
func (p *Pipeline) decodeAudio(dec *ffmpeg.Decoder, track int) {
	defer p.wg.Done()
	var packer *ffmpeg.Packer
	defer func() {
		if dec != nil {
			dec.Close()
		}
		if packer != nil {
			packer.Close()
		}
	}()
	frame := ffmpeg.NewFrame()
	defer frame.Free()
	outRate, ch := p.output().Rate(), p.output().Channels()
	res := ffmpeg.NewResampler(outRate, ch)
	defer func() { res.Close() }()
	var tempo *ffmpeg.Tempo
	tempoRate := 1.0
	defer func() {
		if tempo != nil {
			tempo.Close()
		}
	}()
	gen := p.genA.Load()
	dropBefore := time.Duration(-1)
	var tb ffmpeg.Rational
	var stream *ffmpeg.Stream
	streamIdx := -1 // the audio stream's index in its input
	if dec != nil {
		_, stream = p.stream(track)
		tb, streamIdx = stream.TimeBase(), stream.Index()
	}
	decide := dec != nil     // how the track plays waits for its first packet
	var iec *audioout.IEC    // the stream passing through, nil for PCM
	burstPTS := ffmpeg.NoPTS // the first packet of the burst being packed
	anchored := false
	idle := false          // a history fill needs no sound
	var next time.Duration // the media time the tempo's next output starts at
	var fed time.Duration  // and its next input
	var stretched []float32

	// choose decides how the track plays from its first packet, data:
	// the first of its IEC 61937 streams that packs and opens, or PCM.
	choose := func(data []byte) {
		decide = false
		fs, fallback := p.iecFormats(stream, data)
		mask := passCodecs[stream.Params().CodecName()]
		if mask == PassDTS|PassDTSHD && !dtsHD(stream.Params().Profile(), data) {
			mask = PassDTS
		}
		p.passMask.Store(int64(mask))
		if packer != nil {
			packer.Close()
			packer = nil
		}
		var err error
		var packers []*ffmpeg.Packer
		var packed []audioout.IEC
		for _, f := range fs {
			k, e := ffmpeg.NewPacker(stream.Params(), dtsHDRate(f))
			if e != nil {
				err = cmp.Or(err, e)
				continue
			}
			packers, packed = append(packers, k), append(packed, f)
		}
		var e error
		iec, e = p.useOutput(packed)
		err = cmp.Or(err, e)
		for i, k := range packers {
			if iec != nil && packed[i] == *iec {
				packer = k
			} else {
				k.Close()
			}
		}
		if err != nil {
			fallback = FallbackDevice
		}
		out := p.output()
		info := Output{Rate: out.Rate(), Channels: out.Channels(), Fallback: fallback, Err: err}
		if iec != nil {
			info.Passthrough, info.Codec = true, iec.Codec
		} else if out.Rate() != outRate || out.Channels() != ch {
			outRate, ch = out.Rate(), out.Channels()
			res.Close()
			res = ffmpeg.NewResampler(outRate, ch)
		}
		p.setOutput(info)
	}

	// pack wraps a packet, queueing the bursts it completes.
	pack := func(pkt *ffmpeg.Packet) {
		ts := pkt.PTS()
		if ts == ffmpeg.NoPTS {
			ts = pkt.DTS()
		}
		if burstPTS == ffmpeg.NoPTS {
			burstPTS = ts
		}
		data, err := packer.Pack(pkt)
		if err != nil || len(data) == 0 {
			if err != nil {
				burstPTS = ffmpeg.NoPTS
			}
			return
		}
		c := chunk{data: append([]byte(nil), data...), pts: tb.Duration(burstPTS), perFrame: float64(time.Second) / float64(iec.CarrierRate())}
		burstPTS = ffmpeg.NoPTS
		if dropBefore >= 0 {
			if c.pts+burstDuration(&c, iec.CarrierChannels()) <= dropBefore {
				return
			}
			dropBefore = -1
		}
		p.ring.push(gen, c)
	}

	process := func() bool {
		for {
			err := dec.Receive(frame)
			if err != nil {
				return true
			}
			ts := frame.BestEffortTimestamp()
			if ts == ffmpeg.NoPTS {
				ts = frame.PTS()
			}
			pts := tb.Duration(ts)
			samples, err := res.Convert(frame)
			frame.Unref()
			if err != nil || len(samples) == 0 {
				continue
			}
			if dropBefore >= 0 {
				skip := int((dropBefore - pts) * time.Duration(outRate) / time.Second)
				if skip > 0 {
					if skip*ch >= len(samples) {
						continue
					}
					samples, pts = samples[skip*ch:], dropBefore
				}
				dropBefore = -1
			}
			rate := p.Rate()
			if rate != tempoRate {
				if tempo != nil {
					tempo.Close()
					tempo = nil
				}
				if rate != 1 {
					tempo, _ = ffmpeg.NewTempo(outRate, ch, rate)
				}
				tempoRate, anchored = rate, false
			}
			perFrame := float64(time.Second) / float64(outRate)
			var buf []float32
			if tempo != nil && anchored && absDur(pts-fed) > maxClockDrift {
				// The tempo knows no gap: it starts anew after one.
				tempo.Close()
				tempo, _ = ffmpeg.NewTempo(outRate, ch, rate)
				anchored = false
			}
			if tempo != nil {
				if !anchored {
					next, anchored = pts, true
				}
				fed = pts + time.Duration(float64(len(samples)/ch)*perFrame)
				stretched, _ = tempo.Process(samples, stretched[:0])
				if len(stretched) == 0 {
					continue
				}
				buf = p.ring.copySamples(stretched)
				perFrame *= rate
				pts = next
				next += time.Duration(float64(len(buf)/ch) * perFrame)
			} else {
				buf = p.ring.copySamples(samples)
			}
			if !p.ring.push(gen, chunk{samples: buf, pts: pts, perFrame: perFrame, pooled: true}) {
				return !p.stopped()
			}
		}
	}

	for {
		it, ok := p.aq.get()
		if !ok {
			return
		}
		if it.flush {
			if p.reopenAudio.Swap(false) {
				if dec != nil {
					dec.Close()
					dec = nil
				}
				stream = nil
				if id := p.AudioTrack(); id >= 0 {
					if d, err := p.openAudioDecoder(id); err == nil {
						dec = d
						_, stream = p.stream(id)
						tb, streamIdx = stream.TimeBase(), stream.Index()
					}
				}
				decide = dec != nil
				p.passMask.Store(0)
				if dec == nil {
					// No sound plays: the device goes back to PCM.
					p.useOutput(nil)
					iec = nil
					if packer != nil {
						packer.Close()
						packer = nil
					}
					out := p.output()
					p.setOutput(Output{Rate: out.Rate(), Channels: out.Channels()})
				}
			}
			if dec != nil {
				dec.Flush()
			}
			if packer != nil && !decide {
				// E-AC-3 gathers frames for a burst, TrueHD for a MAT
				// frame; a seek starts anew.
				packer.Close()
				packer, _ = ffmpeg.NewPacker(stream.Params(), dtsHDRate(*iec))
			}
			burstPTS = ffmpeg.NoPTS
			res.Reset()
			if tempo != nil {
				tempo.Close()
				tempo, tempoRate = nil, 1
			}
			gen, anchored, idle = it.gen, false, it.back != nil
			dropBefore = -1
			if it.exact {
				dropBefore = it.target
			}
			continue
		}
		if dec == nil || it.gen != gen || idle || it.pkt != nil && it.pkt.StreamIndex() != streamIdx {
			p.pkts.put(it.pkt)
			continue
		}
		if it.eof {
			if packer == nil && dec.Send(nil) == nil {
				process()
			}
			dec.Flush()
			p.ring.setEOF(gen)
			continue
		}
		if decide {
			choose(it.pkt.Data())
		}
		if packer != nil {
			pack(it.pkt)
		} else if err := dec.Send(it.pkt); err == nil || ffmpeg.IsAgain(err) {
			process()
		}
		p.pkts.put(it.pkt)
	}
}
