package codec

import (
	"testing"
	"unsafe"

	"github.com/ebitengine/purego"
)

// readHardware reads f's visible planes, packed, through its handle as an
// importer reaches them: the CVPixelBuffer's IOSurface.
func readHardware(t *testing.T, f *HardwareFrame) (y, uv []byte, ok bool) {
	t.Helper()
	cv, err := purego.Dlopen("/System/Library/Frameworks/CoreVideo.framework/CoreVideo", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		t.Fatal(err)
	}
	ios, err := purego.Dlopen("/System/Library/Frameworks/IOSurface.framework/IOSurface", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		t.Fatal(err)
	}
	var (
		surfaceOf func(pb uintptr) uintptr
		lock      func(s uintptr, options uint32, seed *uint32) int32
		unlock    func(s uintptr, options uint32, seed *uint32) int32
		base      func(s, plane uintptr) unsafe.Pointer
		stride    func(s, plane uintptr) uintptr
	)
	purego.RegisterLibFunc(&surfaceOf, cv, "CVPixelBufferGetIOSurface")
	purego.RegisterLibFunc(&lock, ios, "IOSurfaceLock")
	purego.RegisterLibFunc(&unlock, ios, "IOSurfaceUnlock")
	purego.RegisterLibFunc(&base, ios, "IOSurfaceGetBaseAddressOfPlane")
	purego.RegisterLibFunc(&stride, ios, "IOSurfaceGetBytesPerRowOfPlane")
	const readOnly = 1
	s := surfaceOf(f.Handle)
	if s == 0 {
		t.Fatal("the frame's pixel buffer has no IOSurface")
	}
	if r := lock(s, readOnly, nil); r != 0 {
		t.Fatalf("IOSurfaceLock: %#x", r)
	}
	defer unlock(s, readOnly, nil)
	sample := 1
	if f.Format == P010 {
		sample = 2
	}
	plane := func(i, n, h int) []byte {
		st := int(stride(s, uintptr(i)))
		return rows(unsafe.Slice((*byte)(base(s, uintptr(i))), st*(h-1)+n), st, n, h)
	}
	w, h := f.Width, f.Height
	return plane(0, w*sample, h), plane(1, (w+1)/2*2*sample, (h+1)/2), true
}
