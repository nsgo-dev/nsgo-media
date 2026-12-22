//go:build !darwin

package codec

import (
	"testing"
	"unsafe"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// readHardware reads f's visible planes, packed, by copying the decoder's
// surface it holds: a DMA-BUF's tiled memory reads right only on a GPU, as
// TestWindowDrawsHardwareFrames does through the handles. ok is false on
// Windows, whose frames hold no surface.
func readHardware(t *testing.T, f *HardwareFrame) (y, uv []byte, ok bool) {
	t.Helper()
	if f.src == nil {
		return nil, nil, false
	}
	sw := ffmpeg.NewFrame()
	defer sw.Free()
	if err := f.src.TransferTo(sw); err != nil {
		t.Fatal(err)
	}
	sample := 1
	if f.Format == P010 {
		sample = 2
	}
	plane := func(i, n, h int) []byte {
		data, st := sw.Plane(i)
		return rows(unsafe.Slice((*byte)(data), st*(h-1)+n), st, n, h)
	}
	w, h := f.Width, f.Height
	return plane(0, w*sample, h), plane(1, (w+1)/2*2*sample, (h+1)/2), true
}
