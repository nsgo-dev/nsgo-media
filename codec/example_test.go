package codec_test

import (
	"errors"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/gpu"

	"github.com/nsgo-dev/nsgo-media/codec"
)

// A hardware frame's planes are imported as two textures, which a shader
// converts to RGB as the frame's Color says. dev comes from a gpu.View's
// OnReady, and dec has DecoderConfig.HardwareFrames set where
// dev.SupportsExternalTexture reports the platform's kind.
func ExampleDecoder_DecodeHardware() {
	var (
		cx     *core.Scope
		dev    *gpu.Device
		dec    *codec.Decoder
		unit   []byte
		planes codec.Frame // reused by every DecodeNV12Into
	)

	f, err := dec.DecodeHardware(unit)
	if errors.Is(err, codec.ErrNotHardware) || errors.Is(err, codec.ErrFramesHeld) {
		// The same unit gives its picture in memory, to upload with
		// dev.WriteTextureRegion: dev.WriteTexture keeps the bytes it is
		// given, which the next picture overwrites here.
		if ok, err := dec.DecodeNV12Into(unit, &planes); err != nil || !ok {
			return
		}
		return
	}
	if err != nil || f == nil { // nil without an error: no picture yet
		return
	}

	formats := [2]gpu.TextureFormat{gpu.FormatR8Unorm, gpu.FormatRG8Unorm}
	if f.Format == codec.P010 {
		formats = [2]gpu.TextureFormat{gpu.FormatR16Unorm, gpu.FormatRG16Unorm}
	}
	var textures [2]*gpu.Texture
	for i, p := range f.Planes {
		desc := gpu.ExternalTextureDesc{
			Width: uint32(p.Width), Height: uint32(p.Height), Format: formats[i],
		}
		switch f.Kind {
		case codec.HardwareIOSurface:
			desc.Kind, desc.Handle, desc.Plane = gpu.ExternalIOSurface, f.Handle, uint32(i)
		case codec.HardwareD3D11Shared:
			desc.Kind, desc.Handle, desc.Plane = gpu.ExternalD3D11Shared, f.Handle, uint32(i)
			desc.KeyedMutex, desc.AcquireKey, desc.ReleaseKey = f.KeyedMutex, f.AcquireKey, f.ReleaseKey
		case codec.HardwareDMABuf:
			desc.Kind, desc.FourCC, desc.Modifier = gpu.ExternalDMABuf, p.FourCC, p.Modifier
			desc.Planes = []gpu.DMABufPlane{{FD: p.FD, Offset: p.Offset, Pitch: p.Pitch}}
		}
		if textures[i], err = dev.ImportTexture(cx, desc); err != nil {
			for _, t := range textures[:i] {
				t.Close()
			}
			f.Release()
			return
		}
	}

	// Draw the textures, and once the FrameFence of the last frame that
	// sampled them signals:
	textures[0].Close()
	textures[1].Close()
	f.Release()
}
