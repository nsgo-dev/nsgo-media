package codec

import (
	"errors"
	"fmt"
	"runtime"
	"sync"

	"github.com/nsgo-dev/nsgo-media/internal/ffmpeg"
	"github.com/nsgo-dev/nsgo-media/internal/gpuframe"
)

var (
	// ErrNotHardware is what DecodeHardware's error wraps when a unit's
	// picture is not in hardware memory a GPU can import: the decoder is
	// or just became a software one, the stream is one its hardware does
	// not take, or the platform would not share the picture, as NVDEC's on
	// Linux never is.
	ErrNotHardware = errors.New("codec: the picture is not a hardware frame")

	// ErrFramesHeld is what DecodeHardware returns while the caller holds
	// DecoderConfig.HardwareFrames frames.
	ErrFramesHeld = errors.New("codec: every hardware frame is held")
)

// HardwareKind is the kind of GPU memory a HardwareFrame is in.
type HardwareKind int

const (
	// HardwareIOSurface is a CVPixelBuffer backed by an IOSurface (macOS
	// and iOS), gpu.ExternalIOSurface.
	HardwareIOSurface HardwareKind = iota + 1
	// HardwareD3D11Shared is a Direct3D 11 texture shared through an NT
	// handle (Windows), gpu.ExternalD3D11Shared.
	HardwareD3D11Shared
	// HardwareDMABuf is a DMA-BUF for each plane (Linux),
	// gpu.ExternalDMABuf.
	HardwareDMABuf
)

// String returns the kind's name.
func (k HardwareKind) String() string {
	switch k {
	case HardwareIOSurface:
		return "iosurface"
	case HardwareD3D11Shared:
		return "d3d11"
	case HardwareDMABuf:
		return "dmabuf"
	}
	return fmt.Sprintf("HardwareKind(%d)", int(k))
}

// hardwareKind is the kind of the platform's frames.
func hardwareKind() HardwareKind {
	switch runtime.GOOS {
	case "darwin", "ios":
		return HardwareIOSurface
	case "windows":
		return HardwareD3D11Shared
	}
	return HardwareDMABuf
}

// HardwareFrame is a decoded picture in GPU memory, for NSGo's
// gpu.Device.ImportTexture or another API that opens the same handles. The
// fields are those of gpu.ExternalTextureDesc, a texture for each plane;
// the example of Decoder.DecodeHardware fills them in.
//
// The frame belongs to the caller until Release. Its picture stays as it is
// until then, through further decoding, Decoder.Flush, a fall back to
// software and Decoder.Close. It is only to be read: the decoder may still
// predict other pictures from it. Its handles are the frame's: never close
// or release them, and retain or duplicate one to keep it past Release.
//
// On macOS, iOS and Linux the picture is complete and needs no
// synchronization. On Windows the GPU may still be writing it, and the
// texture's keyed mutex orders its use: acquire AcquireKey before each read
// and release ReleaseKey after it, as gpu does with KeyedMutex set.
type HardwareFrame struct {
	Kind HardwareKind
	// Format is NV12, or P010 for 10-bit streams.
	Format PixelFormat
	// Width and Height are the picture's visible size in pixels.
	Width, Height int
	// Color says how to convert the samples to RGB.
	Color Color

	// Handle is the CVPixelBufferRef (HardwareIOSurface) or the shared
	// texture's NT handle (HardwareD3D11Shared), both holding every plane.
	Handle uintptr
	// KeyedMutex says the texture has an IDXGIKeyedMutex to acquire with
	// AcquireKey and release with ReleaseKey (HardwareD3D11Shared).
	KeyedMutex bool
	AcquireKey uint64
	ReleaseKey uint64

	// Planes are the luma plane and the interleaved chroma plane.
	Planes [2]HardwarePlane

	release sync.Once
	src     *ffmpeg.Frame // the decoded picture, nil where slot has a copy
	slot    *gpuframe.Slot
	held    *heldFrames
}

// HardwarePlane is one plane of a HardwareFrame.
type HardwarePlane struct {
	// Width and Height are the size to import the plane at, in texels: of
	// one sample in the luma plane, of a Cb and Cr pair in the chroma
	// plane. A picture of odd size has a texel more than its visible size
	// on Windows, whose textures are even.
	Width, Height int
	// FD is the plane's DMA-BUF, which both planes may share, with the
	// plane's byte offset in it, its row pitch, its DRM format (such as
	// DRM_FORMAT_R8) and its DRM format modifier (HardwareDMABuf).
	FD       int
	Offset   uint32
	Pitch    uint32
	FourCC   uint32
	Modifier uint64
}

// Release gives the frame back: its handles close, its fields are cleared
// and the decoder may write another picture into its memory. Call it once
// the GPU is done reading the picture, which for gpu is when the FrameFence
// of the last frame that sampled its textures completes.
//
// Release may run on any goroutine, while the Decoder decodes and after it
// is closed. Releasing a frame again does nothing.
func (f *HardwareFrame) Release() {
	f.release.Do(func() {
		f.slot.Unmap()
		if f.src != nil {
			f.src.Free()
			f.src = nil
		}
		f.held.put(f.slot)
		f.slot = nil
		f.Handle, f.Planes = 0, [2]HardwarePlane{{FD: -1}, {FD: -1}}
	})
}

// heldFrames counts the frames the caller holds, and keeps the slots of
// those released for the next ones while the decoder is a hardware one. It
// outlives its decoder while frames are held.
type heldFrames struct {
	mu      sync.Mutex
	limit   int
	held    int
	free    []*gpuframe.Slot
	retired bool // no frames follow, so slots are freed as they come back
}

// take gives a slot for one more frame, nil when limit are held.
func (h *heldFrames) take() *gpuframe.Slot {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held == h.limit {
		return nil
	}
	h.held++
	if n := len(h.free); n > 0 {
		s := h.free[n-1]
		h.free = h.free[:n-1]
		return s
	}
	return new(gpuframe.Slot)
}

// put takes back the slot of a frame no longer held.
func (h *heldFrames) put(s *gpuframe.Slot) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.held--
	if h.retired {
		s.Free()
		return
	}
	h.free = append(h.free, s)
}

// retire frees the slots of no frame now, and those of held frames as they
// come back: the decoder closed, or fell back to software for good, and
// takes no more.
func (h *heldFrames) retire() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.retired = true
	for _, s := range h.free {
		s.Free()
	}
	h.free = nil
}

// DecodeHardware feeds one access unit and returns the decoded picture
// where the hardware decoder left it, without copying it through memory, or
// (nil, nil) if no picture is ready yet. The caller owns the frame until it
// calls its Release, and may hold DecoderConfig.HardwareFrames frames at
// once, which must be set.
//
// Two errors leave the unit to the caller. Pass the same unit to DecodeNV12,
// DecodeNV12Into or Decode next for its picture, which is not decoded twice:
//
//   - ErrNotHardware: the picture is not in memory a GPU can import. The
//     decoder may be a software one from the start, turn into one when
//     hardware decoding fails, or give single pictures in memory, so test
//     every call's error; DecodeHardware costs nothing extra to call again
//     for the next unit. Where hardware decoding failed, Hardware reports
//     false from then on, and as with the other methods the software
//     decoder has none of the earlier pictures: units predicted from them
//     fail until the next keyframe.
//   - ErrFramesHeld: HardwareFrames frames are held. The unit was not
//     decoded, so it may also be passed to DecodeHardware again once a frame
//     was released.
//
// Units may alternate between DecodeHardware and the other methods.
func (d *Decoder) DecodeHardware(unit []byte) (*HardwareFrame, error) {
	if d.closed {
		return nil, errors.New("codec: decoder is closed")
	}
	if d.held == nil {
		return nil, errors.New("codec: DecodeHardware needs DecoderConfig.HardwareFrames set")
	}
	if len(unit) == 0 {
		return nil, nil
	}
	if d.isPending(unit) {
		return nil, d.pending
	}
	if d.dec.HWDevice == "" {
		return nil, fmt.Errorf("%w: decoding in software", ErrNotHardware)
	}
	slot := d.held.take()
	if slot == nil {
		return nil, ErrFramesHeld
	}
	f, err := d.decodeHardware(unit, slot)
	if f == nil {
		d.held.put(slot)
	}
	return f, err
}

func (d *Decoder) decodeHardware(unit []byte, slot *gpuframe.Slot) (*HardwareFrame, error) {
	ok, err := d.receive(unit)
	if err != nil {
		if fbErr := d.fallbackToSoftware(); fbErr != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: hardware decoding failed: %w", ErrNotHardware, err)
	}
	if !ok {
		return nil, nil
	}
	deep, ok := gpuframe.Depth(d.frame)
	if !ok {
		format := d.frame.Format()
		if d.frame.Hardware() {
			format = d.frame.SoftwareFormat()
		}
		return nil, d.pend(fmt.Errorf("decoded as %s (in hardware: %v)", ffmpeg.PixelFormatName(format), d.frame.Hardware()))
	}
	pic, err := slot.Export(d.frame, deep)
	if err != nil {
		slot.Free()
		return nil, d.pend(err)
	}
	f := &HardwareFrame{
		Kind:   hardwareKind(),
		Format: NV12,
		Width:  d.frame.Width(),
		Height: d.frame.Height(),
		Color:  colorOf(d.frame),
		Handle: pic.Handle,
		slot:   slot,
		held:   d.held,
	}
	if deep {
		f.Format = P010
	}
	if f.Kind == HardwareD3D11Shared {
		f.KeyedMutex, f.AcquireKey, f.ReleaseKey = true, gpuframe.MutexKey, gpuframe.MutexKey
	}
	for i, p := range pic.Planes {
		w, h := pic.Width, pic.Height
		if i == 1 {
			w, h = (w+1)/2, (h+1)/2
		}
		f.Planes[i] = HardwarePlane{
			Width: w, Height: h,
			FD: p.FD, Offset: p.Offset, Pitch: p.Pitch, FourCC: p.FourCC, Modifier: p.Modifier,
		}
	}
	if !gpuframe.Copies {
		if f.src = d.frame.Clone(); f.src == nil {
			slot.Unmap()
			return nil, d.pend(errors.New("out of memory"))
		}
	}
	d.frame.Unref()
	d.pkt.Unref()
	return f, nil
}

// pend keeps the picture in d.frame, which could not be handed out for
// reason, and its unit in d.pkt, for the next call to take.
func (d *Decoder) pend(reason error) error {
	d.pending = fmt.Errorf("%w: %w", ErrNotHardware, reason)
	return d.pending
}
