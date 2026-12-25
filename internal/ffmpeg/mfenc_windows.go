package ffmpeg

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

// mfencVersion is the libavcodec whose private MFContext mfLowLatency reads:
// FFmpeg 9.1's, 63.24.100. Check libavcodec/mfenc.c before changing it. Once
// FFmpeg sets the property as a VT_BOOL, mfLowLatency can go.
const mfencVersion = 63<<16 | 24<<8 | 100

var (
	iidMFTransform   = syscall.GUID{Data1: 0xbf94c121, Data2: 0x5b05, Data3: 0x4e6f, Data4: [8]byte{0x80, 0x00, 0xba, 0x59, 0x89, 0x61, 0x41, 0x4d}}
	avLowLatencyMode = syscall.GUID{Data1: 0x9c27891a, Data2: 0xed7a, Data3: 0x40e1, Data4: [8]byte{0x88, 0xe8, 0xb2, 0x27, 0x27, 0xa0, 0x24, 0xee}}
)

// The vtable slots of the COM methods mfLowLatency calls.
const (
	unknownQueryInterface      = 0
	unknownRelease             = 2
	codecAPISetValue           = 9
	transformSetInputType      = 15
	transformSetOutputType     = 16
	transformInputCurrentType  = 17
	transformOutputCurrentType = 18
	vtBool                     = 11
	variantTrue                = 0xffff
)

// variant is a VARIANT holding an integer.
type variant struct {
	vt    uint16
	_     [3]uint16
	value uint64
	_     uint64
}

// mfLowLatency makes the software H.264 transform give each frame's unit at
// once instead of four frames later. FFmpeg asks for that with
// AVLowLatencyMode as a VT_UI4, which the transform refuses, as it wants a
// VT_BOOL. It takes the property only as the output type is set, so the types
// FFmpeg negotiated are set again after it.
//
// FFmpeg keeps the transform to itself, so this reads it from the encoder's
// private context, whose ICodecAPI comes just before the field of the
// rate_control option. Another libavcodec than the one looked at keeps the
// delay, which Encode's callers must bear with other encoders too.
func (e *Encoder) mfLowLatency() error {
	if avcodecVersion() != mfencVersion {
		return nil
	}
	priv := pp(unsafe.Pointer(e.ctx), offAVCodecContextPrivData)
	opt := avOptFind(priv, "rate_control", nil, 0, 0)
	if opt == nil {
		return nil
	}
	api := pp(priv, uintptr(i32(opt, offAVOptionOffset))-unsafe.Sizeof(uintptr(0)))
	if api == nil {
		return nil
	}
	// What COM reads and writes here must not move meanwhile.
	var pin runtime.Pinner
	defer pin.Unpin()
	v := &struct {
		mft, in, out unsafe.Pointer // IMFTransform and its IMFMediaTypes
		on           variant
	}{on: variant{vt: vtBool, value: variantTrue}}
	pin.Pin(v)
	defer func() {
		for _, obj := range []unsafe.Pointer{v.in, v.out, v.mft} {
			if obj != nil {
				comCall(obj, unknownRelease)
			}
		}
	}()
	if comCall(api, unknownQueryInterface, uintptr(unsafe.Pointer(&iidMFTransform)), uintptr(unsafe.Pointer(&v.mft))) < 0 ||
		comCall(v.mft, transformInputCurrentType, 0, uintptr(unsafe.Pointer(&v.in))) < 0 ||
		comCall(v.mft, transformOutputCurrentType, 0, uintptr(unsafe.Pointer(&v.out))) < 0 ||
		comCall(api, codecAPISetValue, uintptr(unsafe.Pointer(&avLowLatencyMode)), uintptr(unsafe.Pointer(&v.on))) < 0 {
		return nil
	}
	if hr := comCall(v.mft, transformSetOutputType, 0, uintptr(v.out), 0); hr < 0 {
		return fmt.Errorf("low latency output type: %#x", uint32(hr))
	}
	if hr := comCall(v.mft, transformSetInputType, 0, uintptr(v.in), 0); hr < 0 {
		return fmt.Errorf("low latency input type: %#x", uint32(hr))
	}
	return nil
}

// comCall calls the method in slot of the COM object obj's vtable and
// returns its HRESULT.
func comCall(obj unsafe.Pointer, slot uintptr, args ...uintptr) int32 {
	fn := *(*uintptr)(at(pp(obj, 0), slot*unsafe.Sizeof(uintptr(0))))
	hr, _, _ := syscall.SyscallN(fn, append([]uintptr{uintptr(obj)}, args...)...)
	return int32(hr)
}
