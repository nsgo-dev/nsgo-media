package mediafile

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// Trim writes the part of the video file at src from start to end into an MP4 or MOV file at dst, chosen by its extension (.mp4, .m4v or .mov), without decoding or encoding: the packets are copied as they are, so the cut is fast and loses no quality. Times count from the first video track's first picture, as VideoReader.Frame's do.
//
// The copy begins at the keyframe at or before start, and an edit list hides the pictures before start, so players that follow edit lists, such as AVFoundation and FFmpeg, start on the picture showing at start; its first frame begins with that picture, so the file lasts end minus that picture's start, at most a frame longer than end minus start. Pictures after end that the kept ones refer to are copied as well and hidden the same way. The first video track and every audio track are copied, with their codec parameters, the video's rotation and timescale, and the audio over the same span, cut to the sample by the edit list; other tracks are left out. An end past the file's end copies to the end.
//
// Like CreateVideo, Trim writes beside dst under a temporary name and moves the file to dst only when it is finished, so a failure leaves nothing at dst; dst may be src.
func Trim(src, dst string, start, end time.Duration) error {
	if start < 0 || end <= start {
		return fmt.Errorf("mediafile: trim from %v to %v; give 0 <= start < end", start, end)
	}
	container, err := containerOf(dst, "")
	if err != nil {
		return err
	}
	if container != MP4 && container != MOV {
		return fmt.Errorf("mediafile: Trim writes MP4 or MOV, not %s", container)
	}
	if err := ffmpeg.Load(); err != nil {
		return err
	}
	srcAbs, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	abs, tmp, err := createTemp(dst)
	if err != nil {
		return err
	}
	return moveDone(tmp, abs, trim(srcAbs, tmp, container, start, end))
}

// trimTrack is a copied track: its stream in the output, its time base, and for audio the packet before the span, which the decoder needs to begin the span's first.
type trimTrack struct {
	out    int
	tb     ffmpeg.Rational
	shift  int64 // the source timestamp that becomes 0
	end    int64 // the source timestamp the span ends at
	prior  *ffmpeg.Packet
	copied bool // a packet of the span is written
	done   bool
}

// trim copies src's span into the file tmp as container.
func trim(src, tmp, container string, start, end time.Duration) error {
	in, err := ffmpeg.Open("file:"+src, nil, new(atomic.Bool))
	if err != nil {
		return err
	}
	defer in.Close()
	var video *ffmpeg.Stream
	var audio []*ffmpeg.Stream
	for _, s := range in.Format.Streams() {
		switch t := s.Params().Type(); {
		case t == ffmpeg.MediaVideo && video == nil && !s.AttachedPicture():
			video = s
		case t == ffmpeg.MediaAudio:
			audio = append(audio, s)
		default:
			s.SetDiscard(ffmpeg.DiscardAll)
		}
	}
	if video == nil {
		return errors.New("mediafile: the file has no video track")
	}
	tb := video.TimeBase()
	first := video.StartTime()
	if first == ffmpeg.NoPTS {
		first = 0
	}
	units := func(d time.Duration) int64 {
		return first + int64(math.Round(d.Seconds()*float64(tb.Den)/float64(tb.Num)))
	}
	if d := video.DurationTS(); d > 0 && units(start) >= first+d {
		return fmt.Errorf("mediafile: start %v is past the video's end at %v", start, tb.Duration(d))
	}
	pkt := ffmpeg.NewPacket()
	if pkt == nil {
		return errors.New("mediafile: out of memory")
	}
	defer pkt.Free()
	seek, shift, err := trimStart(in, video, pkt, first, units(start))
	if err != nil {
		return err
	}

	mux, err := ffmpeg.NewMuxer("file:"+tmp, container)
	if err != nil {
		return err
	}
	defer mux.Close()
	// Codec tags of MP4 and MOV hold in either; another source's, such as AVI's, are the muxer's to choose.
	keepTag := strings.HasPrefix(in.Format.FormatName(), "mov")
	v := &trimTrack{tb: tb, shift: shift, end: units(end)}
	if v.out, err = mux.AddCopy(video.Params(), tb, keepTag); err != nil {
		return err
	}
	tracks := map[int]*trimTrack{video.Index(): v}
	for _, s := range audio {
		a := &trimTrack{tb: s.TimeBase()}
		a.shift = ffmpeg.Rescale(shift, tb, a.tb)
		a.end = ffmpeg.Rescale(v.end, tb, a.tb)
		if a.out, err = mux.AddCopy(s.Params(), a.tb, keepTag); err != nil {
			return err
		}
		if a.prior = ffmpeg.NewPacket(); a.prior == nil {
			return errors.New("mediafile: out of memory")
		}
		defer a.prior.Free()
		tracks[s.Index()] = a
	}
	opts := map[string]string{}
	if tb.Num == 1 {
		opts["video_track_timescale"] = fmt.Sprint(tb.Den)
	}
	if container == MP4 {
		opts["movflags"] = "+faststart"
	}
	if err := mux.Start(opts); err != nil {
		return err
	}
	if err := seek(); err != nil {
		return err
	}
	if err := trimCopy(in, mux, pkt, v, tracks); err != nil {
		return err
	}
	if err := mux.Finish(); err != nil {
		return err
	}
	return mux.Close()
}

// trimStart finds the keyframe the copy begins at, the last at or before target that starts no later than target, and the start of the picture showing at target, the timestamp the copy shifts to 0. It returns the seek back to that keyframe.
func trimStart(in *ffmpeg.Input, video *ffmpeg.Stream, pkt *ffmpeg.Packet, first, target int64) (func() error, int64, error) {
	idx := video.Index()
	var back int64
	step := max(video.TimeBase().Units(time.Second), 1)
	for {
		ts := first
		atStart := target-back <= first
		if !atStart {
			ts = target - back
		}
		maxTS := ts
		if err := in.Format.Seek(idx, math.MinInt64, ts, maxTS, 0); err != nil {
			if !atStart {
				back = max(back*2, step)
				continue
			}
			maxTS = math.MaxInt64
			if err := in.Format.Seek(idx, math.MinInt64, ts, maxTS, 0); err != nil {
				return nil, 0, err
			}
		}
		seek := func() error { return in.Format.Seek(idx, math.MinInt64, ts, maxTS, 0) }
		// The pictures from the keyframe up to the first decoded after target, past which every one starts later.
		key, shown, earliest := true, ffmpeg.NoPTS, ffmpeg.NoPTS
		read, late := false, false
		for {
			err := in.Format.ReadPacket(pkt)
			if ffmpeg.IsEOF(err) {
				break
			}
			if err != nil {
				return nil, 0, err
			}
			if pkt.StreamIndex() != idx {
				pkt.Unref()
				continue
			}
			pts, dts := pkt.PTS(), pkt.DTS()
			if pts == ffmpeg.NoPTS {
				pts = dts
			}
			if !read {
				read, key = true, pkt.Key()
				if late = pts > target && !atStart; late {
					pkt.Unref()
					break
				}
			}
			pkt.Unref()
			if earliest == ffmpeg.NoPTS || pts < earliest {
				earliest = pts
			}
			if pts <= target && (shown == ffmpeg.NoPTS || pts > shown) {
				shown = pts
			}
			if dts != ffmpeg.NoPTS && dts > target {
				break
			}
		}
		if !read && atStart {
			return nil, 0, errors.New("mediafile: the video track has no picture")
		}
		if !read || late {
			back = max(back*2, step)
			continue
		}
		if !key {
			return nil, 0, errors.New("mediafile: the video track does not begin at a keyframe where it is cut")
		}
		if shown == ffmpeg.NoPTS {
			// Only a target before the first picture or a seek that went too late gets here.
			if !atStart {
				back = max(back*2, step)
				continue
			}
			shown = earliest
		}
		return seek, shown, nil
	}
}

// trimCopy copies the packets of the span from where the seek left the input. A video packet starting at or after the end is held until a packet of the span follows it, which shows it to be a picture the span refers to: it is copied then, hidden at the end with no duration, and otherwise dropped.
func trimCopy(in *ffmpeg.Input, mux *ffmpeg.Muxer, pkt *ffmpeg.Packet, v *trimTrack, tracks map[int]*trimTrack) error {
	var held []*ffmpeg.Packet
	defer func() {
		for _, h := range held {
			h.Free()
		}
	}()
	write := func(t *trimTrack, p *ffmpeg.Packet, pts, dts int64, hidden bool) error {
		if dts != ffmpeg.NoPTS {
			dts -= t.shift
		}
		p.SetTimestamps(pts-t.shift, dts)
		p.SetDiscard(hidden)
		if d := p.DurationTS(); d > 0 && pts+d > t.end {
			p.SetDuration(t.end - pts)
		}
		return mux.Write(t.out, p)
	}
	for {
		done := true
		for _, t := range tracks {
			done = done && t.done
		}
		if done {
			return nil
		}
		err := in.Format.ReadPacket(pkt)
		if ffmpeg.IsEOF(err) {
			return nil
		}
		if err != nil {
			return err
		}
		t := tracks[pkt.StreamIndex()]
		if t == nil || t.done {
			pkt.Unref()
			continue
		}
		pts, dts := pkt.PTS(), pkt.DTS()
		if pts == ffmpeg.NoPTS {
			pts = dts
		}
		if pts == ffmpeg.NoPTS {
			pkt.Unref()
			return errors.New("mediafile: a packet has no timestamp")
		}
		if t != v {
			// Audio: the packets overlapping the span, after the one before it.
			switch {
			case pts >= t.end:
				t.done = true
				pkt.Unref()
				continue
			case pts+pkt.DurationTS() <= t.shift && !t.copied:
				t.prior.Unref()
				pkt.MoveTo(t.prior)
				continue
			}
			if !t.copied && t.prior.Size() > 0 {
				ppts, pdts := t.prior.PTS(), t.prior.DTS()
				if ppts == ffmpeg.NoPTS {
					ppts = pdts
				}
				if err := write(t, t.prior, ppts, pdts, false); err != nil {
					return err
				}
			}
			t.copied = true
			if err := write(t, pkt, pts, dts, false); err != nil {
				return err
			}
			continue
		}
		if !t.copied && !pkt.Key() {
			pkt.Unref()
			return errors.New("mediafile: the video track does not begin at a keyframe where it is cut")
		}
		if dts != ffmpeg.NoPTS && dts >= t.end {
			// This and every later picture start at or after the end.
			t.done = true
			pkt.Unref()
			continue
		}
		if pts >= t.end {
			h := ffmpeg.NewPacket()
			if h == nil {
				pkt.Unref()
				return errors.New("mediafile: out of memory")
			}
			pkt.MoveTo(h)
			held = append(held, h)
			continue
		}
		for len(held) > 0 {
			// At the end with no duration the picture extends the edit list by nothing, and as a packet to discard players decode it but never show it.
			h := held[0]
			held = held[1:]
			h.SetDuration(0)
			err := write(t, h, t.end, h.DTS(), true)
			h.Free()
			if err != nil {
				return err
			}
		}
		t.copied = true
		if err := write(t, pkt, pts, dts, false); err != nil {
			return err
		}
	}
}
