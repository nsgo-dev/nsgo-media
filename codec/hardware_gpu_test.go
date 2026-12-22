package codec

import (
	"encoding/binary"
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/gpu"
	_ "github.com/nsgo-dev/nsgo/gpu/headless"
)

// samplesWGSL draws a picture's samples as they are: Y, Cb and Cr in R, G
// and B.
const samplesWGSL = `
@group(0) @binding(0) var luma: texture_2d<f32>;
@group(0) @binding(1) var chroma: texture_2d<f32>;
@group(0) @binding(2) var samp: sampler;

struct VOut {
	@builtin(position) pos: vec4<f32>,
	@location(0) uv: vec2<f32>,
}

@vertex
fn vs_main(@location(0) uv: vec2<f32>) -> VOut {
	var out: VOut;
	out.pos = vec4<f32>(uv.x * 2.0 - 1.0, 1.0 - uv.y * 2.0, 0.0, 1.0);
	out.uv = uv;
	return out;
}

@fragment
fn fs_main(in: VOut) -> @location(0) vec4<f32> {
	return vec4<f32>(textureSample(luma, samp, in.uv).r, textureSample(chroma, samp, in.uv).rg, 1.0);
}
`

// sampleDrawer draws hardware frames with samplesWGSL on dev.
type sampleDrawer struct {
	dev     *gpu.Device
	layout  *gpu.BindGroupLayout
	pipe    *gpu.Pipeline
	sampler *gpu.Sampler
	quad    *gpu.Buffer
}

func newSampleDrawer(dev *gpu.Device) (*sampleDrawer, error) {
	d := &sampleDrawer{dev: dev}
	mod, err := gpu.CompileShader(gpu.ShaderDesc{Source: samplesWGSL})
	if err != nil {
		return nil, err
	}
	if d.layout, err = dev.CreateBindGroupLayout(nil, []gpu.BindGroupLayoutEntry{
		{Binding: 0, Visibility: gpu.StageFragment, Type: gpu.BindingTexture},
		{Binding: 1, Visibility: gpu.StageFragment, Type: gpu.BindingTexture},
		{Binding: 2, Visibility: gpu.StageFragment, Type: gpu.BindingSampler},
	}); err != nil {
		return nil, err
	}
	if d.sampler, err = dev.CreateSampler(nil, gpu.SamplerDesc{AddressU: gpu.AddressClampToEdge, AddressV: gpu.AddressClampToEdge}); err != nil {
		return nil, err
	}
	var quad []byte
	for _, v := range []float32{0, 0, 1, 0, 1, 1, 0, 0, 1, 1, 0, 1} {
		quad = binary.LittleEndian.AppendUint32(quad, math.Float32bits(v))
	}
	if d.quad, err = dev.CreateBuffer(nil, gpu.BufferDesc{Size: uint64(len(quad)), Usage: gpu.UsageVertex, Data: quad}); err != nil {
		return nil, err
	}
	d.pipe, err = dev.CreatePipeline(nil, gpu.PipelineDesc{
		Vertex:        gpu.ShaderStage{Module: mod, EntryPoint: "vs_main"},
		Fragment:      gpu.ShaderStage{Module: mod, EntryPoint: "fs_main"},
		Layouts:       []*gpu.BindGroupLayout{d.layout},
		VertexBuffers: []gpu.VertexBufferLayout{{Stride: 8, Attributes: []gpu.VertexAttribute{{Format: gpu.VertexFloat32x2}}}},
		Primitive:     gpu.PrimitiveState{Topology: gpu.TopologyTriangleList},
		Targets:       []gpu.ColorTargetState{{Format: dev.SurfaceFormat()}},
	})
	return d, err
}

// draw imports f's planes and draws them over the surface. The caller
// closes the textures and releases f once the fence signals.
func (d *sampleDrawer) draw(f *HardwareFrame) (planes [2]*gpu.Texture, fence *gpu.FrameFence, err error) {
	formats := [2]gpu.TextureFormat{gpu.FormatR8Unorm, gpu.FormatRG8Unorm}
	if f.Format == P010 {
		formats = [2]gpu.TextureFormat{gpu.FormatR16Unorm, gpu.FormatRG16Unorm}
	}
	for i, p := range f.Planes {
		desc := gpu.ExternalTextureDesc{
			Width: uint32(p.Width), Height: uint32(p.Height), Format: formats[i],
			Handle: f.Handle, Plane: uint32(i),
			KeyedMutex: f.KeyedMutex, AcquireKey: f.AcquireKey, ReleaseKey: f.ReleaseKey,
			FourCC: p.FourCC, Modifier: p.Modifier,
		}
		switch f.Kind {
		case HardwareIOSurface:
			desc.Kind = gpu.ExternalIOSurface
		case HardwareD3D11Shared:
			desc.Kind = gpu.ExternalD3D11Shared
		case HardwareDMABuf:
			desc.Kind = gpu.ExternalDMABuf
			desc.Planes = []gpu.DMABufPlane{{FD: p.FD, Offset: p.Offset, Pitch: p.Pitch}}
		}
		if planes[i], err = d.dev.ImportTexture(nil, desc); err != nil {
			return planes, nil, err
		}
	}
	group, err := d.dev.CreateBindGroup(nil, d.layout, []gpu.BindGroupEntry{
		{Binding: 0, Texture: planes[0]},
		{Binding: 1, Texture: planes[1]},
		{Binding: 2, Sampler: d.sampler},
	})
	if err != nil {
		return planes, nil, err
	}
	fr := d.dev.BeginFrame(time.Now())
	pass := fr.BeginRenderPass(gpu.RenderPassDesc{ColorAttachments: []gpu.ColorAttachment{{
		LoadOp: gpu.LoadClear, StoreOp: gpu.StoreStore, ClearColor: core.RGBA(0x000000, 1),
	}}})
	pass.SetPipeline(d.pipe)
	pass.SetBindGroup(0, group)
	pass.SetVertexBuffer(0, d.quad, 0)
	pass.Draw(6, 0)
	pass.End()
	fr.Submit()
	return planes, fr.Fence(), nil
}

// refused fails the test for err, what the GPU said to picture i's import.
// On a Linux machine with more than one GPU it skips it if that is the first
// picture, as the GPU drawing may not read the memory of the one decoding.
func refused(t *testing.T, i int, err error) {
	t.Helper()
	if nodes, _ := filepath.Glob("/dev/dri/renderD*"); i == 0 && len(nodes) > 1 {
		t.Skipf("the GPU drawing may not be the one decoding, of %v: %v", nodes, err)
	}
	t.Fatal(err)
}

// Frames imported with gpu.Device.ImportTexture on the machine's GPU sample
// as the stream's own samples, several held at once and released as the GPU
// is done with them.
func TestDrawHardwareFrames(t *testing.T) {
	const w, h = 320, 184
	hardwareDecoder(t, 1)
	// A decoder that saw only the pictures drawn, cropped alike.
	d := newDecoder(t, DecoderConfig{HardwareFrames: 3})
	r, err := gpu.NewHardwareRenderer(w, h, gpu.FormatUndefined)
	if err != nil {
		t.Skipf("no hardware GPU here: %v", err)
	}
	defer r.Close()
	kind := map[HardwareKind]gpu.ExternalTextureKind{
		HardwareIOSurface: gpu.ExternalIOSurface, HardwareD3D11Shared: gpu.ExternalD3D11Shared, HardwareDMABuf: gpu.ExternalDMABuf,
	}[hardwareKind()]
	if !r.Device().SupportsExternalTexture(kind) {
		t.Skipf("the GPU imports no %v textures", hardwareKind())
	}
	draw, err := newSampleDrawer(r.Device())
	if err != nil {
		t.Fatal(err)
	}
	type shown struct {
		f      *HardwareFrame
		planes [2]*gpu.Texture
		fence  *gpu.FrameFence
	}
	var showing []shown
	retire := func(s shown) {
		s.fence.Wait()
		s.planes[0].Close()
		s.planes[1].Close()
		s.f.Release()
	}
	for i := range 12 {
		p := pcmPicture{mbw: 20, mbh: 12, h: h, seed: i}
		if len(showing) == 3 {
			if _, err := d.DecodeHardware(p.unit()); !errors.Is(err, ErrFramesHeld) {
				t.Fatalf("with 3 frames held DecodeHardware = %v", err)
			}
			retire(showing[0])
			showing = showing[1:]
		}
		f, err := d.DecodeHardware(p.unit())
		if err != nil {
			t.Fatal(err)
		}
		planes, fence, err := draw.draw(f)
		if err != nil {
			t.Fatal(err)
		}
		showing = append(showing, shown{f, planes, fence})
		img, err := r.Image()
		if err != nil {
			t.Fatal(err)
		}
		if err := r.LastError(); err != nil {
			refused(t, i, err)
		}
		wrong := 0
		for y := range h {
			for x := range w {
				c := img.RGBAAt(x, y)
				want := [3]byte{p.luma(x, y), p.chroma(0, x/2, y/2), p.chroma(1, x/2, y/2)}
				if got := [3]byte{c.R, c.G, c.B}; got != want {
					if wrong == 0 {
						t.Errorf("picture %d: the sample at (%d, %d) is %v, want %v", i, x, y, got, want)
					}
					wrong++
				}
			}
		}
		if wrong > 0 {
			t.Fatalf("picture %d: %d of %d samples are wrong", i, wrong, w*h)
		}
	}
	for _, s := range showing {
		retire(s)
	}
}
