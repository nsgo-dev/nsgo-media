// Package gpuframe shares hardware decoders' pictures with a GPU device
// drawing them, without a copy through memory: as VideoToolbox's
// CVPixelBuffers on macOS and iOS, as Direct3D 11 textures shared through
// NT handles on Windows, and as DMA-BUFs on Linux.
package gpuframe

import (
	"errors"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
)

// Picture is where an exported picture is.
type Picture struct {
	// Width and Height are the size its luma plane is imported at, which
	// on Windows is rounded up to even.
	Width, Height int
	// Handle is the picture's CVPixelBufferRef, which the decoded frame
	// holds, or the shared texture's NT handle; ID tells apart the
	// textures one handle value names over time.
	Handle uintptr
	ID     uint64
	// Planes are the luma and chroma planes' DMA-BUFs.
	Planes [2]Plane
}

// Plane is one plane of a picture exported as DMA-BUF.
type Plane struct {
	FD       int
	Offset   uint32
	Pitch    uint32
	FourCC   uint32
	Modifier uint64
}

// MutexKey is the key a shared texture's keyed mutex is acquired and
// released with to read it (Windows).
const MutexKey = 1

var errNoGPU = errors.New("gpuframe: pictures cannot go to the GPU here")

// A Slot holds what the platform made to export one picture at a time, and
// is reused for the next: Export fills it, Unmap ends the picture's use and
// Free frees all it holds. The zero Slot is ready.

// Depth reports whether f is a hardware picture of a format Export takes,
// NV12 or P010, and whether it is deep: 16-bit planes holding 10 bits
// (P010), not 8 (NV12).
func Depth(f *ffmpeg.Frame) (deep, ok bool) {
	if !f.Hardware() {
		return false, false
	}
	switch ffmpeg.PixelFormatName(f.SoftwareFormat()) {
	case "nv12":
		return false, true
	case "p010le":
		return true, true
	}
	return false, false
}
