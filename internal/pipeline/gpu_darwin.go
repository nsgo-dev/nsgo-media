package pipeline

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
				cv.err = fmt.Errorf("pipeline: CoreVideo: %v", r)
			}
		}()
		purego.RegisterLibFunc(&cv.ioSurface, h, "CVPixelBufferGetIOSurface")
		purego.RegisterLibFunc(&cv.planes, h, "CVPixelBufferGetPlaneCount")
		purego.RegisterLibFunc(&cv.planeW, h, "CVPixelBufferGetWidthOfPlane")
		purego.RegisterLibFunc(&cv.planeH, h, "CVPixelBufferGetHeightOfPlane")
	})
	return cv.err
}

var errNoIOSurface = errors.New("pipeline: the pixel buffer has no IOSurface, or not the picture's planes")

// gpuState is empty: a VideoToolbox picture's pixel buffer is its
// frame's, held while the frame is out of the pool.
type gpuState struct{}

// export hands the views the picture's CVPixelBuffer, whose IOSurface
// they import a plane at a time.
func (*gpuState) export(src *ffmpeg.Frame, pic *GPUPicture) error {
	pb, ok := src.VideoToolbox()
	if !ok {
		return errNoGPU
	}
	if err := loadCV(); err != nil {
		return err
	}
	// The views import planes of exactly the picture's size.
	if cv.ioSurface(pb) == 0 || cv.planes(pb) != 2 ||
		int(cv.planeW(pb, 0)) != pic.Width || int(cv.planeH(pb, 0)) != pic.Height ||
		int(cv.planeW(pb, 1)) != (pic.Width+1)/2 || int(cv.planeH(pb, 1)) != (pic.Height+1)/2 {
		return errNoIOSurface
	}
	pic.Handle = uintptr(pb)
	return nil
}

func (*gpuState) unmap() {}
func (*gpuState) free()  {}

// gpuSurfaces are the hardware surfaces frames on the GPU hold: one for
// each frame of the pool.
const gpuSurfaces = poolFrames
