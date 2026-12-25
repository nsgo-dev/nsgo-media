package ffmpeg

import (
	"errors"
	"fmt"
)

// colorTagger writes into a stream's parameter sets, or AV1's sequence
// headers, that its samples are limited-range BT.709, for encoders that leave
// it out: FFmpeg's Media Foundation wrapper drops the context's color.
type colorTagger struct {
	bsf  ptr     // AVBSFContext, nil once it failed
	kept *Packet // the packet being filtered, in case it fails
}

// newColorTagger returns a colorTagger for streams of codecID.
func newColorTagger(codecID int32) (*colorTagger, error) {
	var filter string
	switch name := avcodecGetName(codecID); name {
	case "h264", "hevc":
		filter = name + "_metadata=matrix_coefficients=1:video_full_range_flag=0"
	case "av1":
		filter = "av1_metadata=matrix_coefficients=1:color_range=tv"
	default:
		return nil, fmt.Errorf("ffmpeg: no color tags for %s", name)
	}
	t := &colorTagger{kept: avPacketAlloc()}
	if t.kept == nil {
		return nil, errors.New("ffmpeg: out of memory")
	}
	if err := check(avBsfListParseStr(filter, &t.bsf)); err != nil {
		t.close()
		return nil, fmt.Errorf("ffmpeg: %s: %w", filter, err)
	}
	*(*int32)(at(pp(t.bsf, offAVBSFContextParIn), offAVCodecParametersCodecId)) = codecID
	if err := check(avBsfInit(t.bsf)); err != nil {
		t.close()
		return nil, fmt.Errorf("ffmpeg: %s: %w", filter, err)
	}
	return t, nil
}

// tag tags p, a keyframe. A packet the filter cannot read stays as it is, and
// so do those after it: a picture in the wrong shade is better than none.
func (t *colorTagger) tag(p *Packet) {
	if t.bsf == nil || check(avPacketRef(t.kept, p)) != nil {
		return
	}
	err := check(avBsfSendPacket(t.bsf, p))
	if err == nil {
		err = check(avBsfReceivePacket(t.bsf, p))
	}
	if err != nil {
		avBsfFree(&t.bsf)
		p.Unref()
		t.kept.MoveTo(p)
		return
	}
	t.kept.Unref()
}

func (t *colorTagger) close() {
	if t.bsf != nil {
		avBsfFree(&t.bsf)
	}
	t.kept.Free()
}
