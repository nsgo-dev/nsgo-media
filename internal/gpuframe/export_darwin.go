package gpuframe

import (
	"errors"
	"fmt"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// Core Video, whose pixel buffers VideoToolbox decodes into.
var cv struct {
	once      sync.Once
	err       error
	ioSurface func(pb unsafe.Pointer) uintptr
	planes    func(pb unsafe.Pointer) uintptr
	planeW    func(pb unsafe.Pointer, plane uintptr) uintptr
	planeH    func(pb unsafe.Pointer, plane uintptr) uintptr
}

func loadCV() error {
	cv.once.Do(func() {
		h, err := purego.Dlopen("/System/Library/Frameworks/CoreVideo.framework/CoreVideo", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			cv.err = err
			return
		}
		defer func() {
			if r := recover(); r != nil {
				cv.err = fmt.Errorf("gpuframe: CoreVideo: %v", r)
			}
		}()
		purego.RegisterLibFunc(&cv.ioSurface, h, "CVPixelBufferGetIOSurface")
		purego.RegisterLibFunc(&cv.planes, h, "CVPixelBufferGetPlaneCount")
		purego.RegisterLibFunc(&cv.planeW, h, "CVPixelBufferGetWidthOfPlane")
		purego.RegisterLibFunc(&cv.planeH, h, "CVPixelBufferGetHeightOfPlane")
	})
	return cv.err
}

var errNoIOSurface = errors.New("gpuframe: the pixel buffer has no IOSurface, or not the picture's planes")

// Slot is empty: a VideoToolbox picture's pixel buffer is its frame's.
type Slot struct{}

// Export gives the picture's CVPixelBuffer, whose IOSurface is imported a
// plane at a time. It is src's: keep src while the picture is in use.
func (*Slot) Export(src *ffmpeg.Frame, deep bool) (Picture, error) {
	pb, ok := src.VideoToolbox()
	if !ok {
		return Picture{}, errNoGPU
	}
	if err := loadCV(); err != nil {
		return Picture{}, err
	}
	// Planes are imported at exactly the picture's size.
	w, h := src.Width(), src.Height()
	if cv.ioSurface(pb) == 0 || cv.planes(pb) != 2 ||
		int(cv.planeW(pb, 0)) != w || int(cv.planeH(pb, 0)) != h ||
		int(cv.planeW(pb, 1)) != (w+1)/2 || int(cv.planeH(pb, 1)) != (h+1)/2 {
		return Picture{}, errNoIOSurface
	}
	return Picture{Width: w, Height: h, Handle: uintptr(pb)}, nil
}

func (*Slot) Unmap() {}
func (*Slot) Free()  {}

// Supported is 1 where pictures export, else 0.
const Supported = 1

// Copies reports that a Slot holds a copy of its picture, so the decoded
// frame need not outlive Export.
const Copies = false
