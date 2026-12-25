package codec

import "github.com/nsgo-dev/nsgo-media/internal/ffmpeg"

// Color says how a decoded picture's YUV samples stand for color, as its
// stream declares it. Nothing is guessed: what the stream leaves out is
// reported as unspecified, and the caller chooses what to assume, commonly
// limited range, and BT.709 for pictures of 720 rows or more and BT.601
// below.
//
// VP8 streams cannot declare color: theirs is always BT.601.
//
// A Decoder keeps what an H.264 stream last said: parameter sets that leave
// color out after others declared it do not make it unspecified again. Open
// a new Decoder for a new stream.
type Color struct {
	Matrix    ColorMatrix
	Range     ColorRange
	Transfer  ColorTransfer
	Primaries ColorPrimaries
}

// ColorMatrix is a MatrixCoefficients code point of ITU-T H.273, the matrix
// that made YUV of RGB. Code points without a constant here are reported as
// they are.
type ColorMatrix int

const (
	// MatrixRGB is the identity: the planes hold G, B and R.
	MatrixRGB         ColorMatrix = 0
	MatrixBT709       ColorMatrix = 1
	MatrixUnspecified ColorMatrix = 2
	// MatrixBT470BG and MatrixSMPTE170M are BT.601, of 625-line and
	// 525-line video, with the same coefficients.
	MatrixBT470BG   ColorMatrix = 5
	MatrixSMPTE170M ColorMatrix = 6
	// MatrixBT2020 is BT.2020 with non-constant luminance.
	MatrixBT2020 ColorMatrix = 9
)

// Coefficients returns the weights of R and B in luma, from which the
// conversion to RGB follows (G's is 1-kr-kb). ok is false for
// MatrixUnspecified and for matrices no such weights describe.
func (m ColorMatrix) Coefficients() (kr, kb float64, ok bool) {
	switch m {
	case MatrixBT709:
		return 0.2126, 0.0722, true
	case 4: // FCC
		return 0.30, 0.11, true
	case MatrixBT470BG, MatrixSMPTE170M:
		return 0.299, 0.114, true
	case 7: // SMPTE 240M
		return 0.212, 0.087, true
	case MatrixBT2020:
		return 0.2627, 0.0593, true
	}
	return 0, 0, false
}

// ColorRange is which code values the samples use.
type ColorRange int

const (
	// RangeUnspecified is a stream that does not say, for which H.264
	// infers limited range. HEVC and AV1 decoders report RangeLimited
	// then, applying their standards' own default.
	RangeUnspecified ColorRange = 0
	// RangeLimited has 8-bit luma in 16 to 235 and chroma in 16 to 240,
	// and deeper samples in the same share of their range.
	RangeLimited ColorRange = 1
	// RangeFull uses every code value.
	RangeFull ColorRange = 2
)

// ColorTransfer is a TransferCharacteristics code point of ITU-T H.273.
// Code points without a constant here are reported as they are.
type ColorTransfer int

const (
	TransferBT709       ColorTransfer = 1
	TransferUnspecified ColorTransfer = 2
	TransferSMPTE170M   ColorTransfer = 6
	TransferSRGB        ColorTransfer = 13
	// TransferPQ is SMPTE ST 2084, as HDR10 uses.
	TransferPQ ColorTransfer = 16
	// TransferHLG is ARIB STD-B67.
	TransferHLG ColorTransfer = 18
)

// ColorPrimaries is a ColourPrimaries code point of ITU-T H.273. Code
// points without a constant here are reported as they are.
type ColorPrimaries int

const (
	PrimariesBT709       ColorPrimaries = 1
	PrimariesUnspecified ColorPrimaries = 2
	PrimariesBT470BG     ColorPrimaries = 5
	PrimariesSMPTE170M   ColorPrimaries = 6
	PrimariesBT2020      ColorPrimaries = 9
	PrimariesDisplayP3   ColorPrimaries = 12
)

// colorOf is the color description of f, whose FFmpeg enums are H.273's
// code points.
func colorOf(f *ffmpeg.Frame) Color {
	return Color{
		Matrix:    ColorMatrix(f.ColorSpace()),
		Range:     ColorRange(f.ColorRange()),
		Transfer:  ColorTransfer(f.ColorTrc()),
		Primaries: ColorPrimaries(f.ColorPrimaries()),
	}
}

// colorSpace is the matrix Encoder makes YUV of RGB with for codec: BT.709,
// but BT.601 for VP8, whose streams cannot name another.
func colorSpace(codec string) int32 {
	if codec == VP8 {
		return ffmpeg.ColorSpaceBT470BG
	}
	return ffmpeg.ColorSpaceBT709
}
