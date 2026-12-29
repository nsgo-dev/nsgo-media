package player

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/gpu"
	"github.com/nsgo-dev/nsgo/nsgotest"

	"github.com/nsgo-dev/nsgo-media/internal/pipeline"
)

func BenchmarkUpdateCuesSteady(b *testing.B) {
	var sb strings.Builder
	for i := range 2000 {
		sec := i * 3
		h, m, s := sec/3600, (sec%3600)/60, sec%60
		sec2 := sec + 2
		h2, m2, s2 := sec2/3600, (sec2%3600)/60, sec2%60
		fmt.Fprintf(&sb, "%d\n%02d:%02d:%02d,000 --> %02d:%02d:%02d,500\nSubtitle line %d\n\n",
			i+1, h, m, s, h2, m2, s2, i)
	}
	subPath := filepath.Join(b.TempDir(), "bench.srt")
	if err := os.WriteFile(subPath, []byte(sb.String()), 0o600); err != nil {
		b.Fatal(err)
	}

	clipPath, err := filepath.Abs(filepath.Join(testdata(), "av.mkv"))
	if err != nil {
		b.Fatal(err)
	}
	var p *Player
	app := nsgotest.Start(b, func(cx *core.Scope) core.Node {
		p = New(cx)
		p.openOutput = silent
		p.Open(clipPath)
		return View{Player: p, TestID: "video", Style: core.Style{Width: core.Pt(320), Height: core.Pt(180)}}
	})
	deadline := time.Now().Add(5 * time.Second)
	for p.State() == Opening {
		if time.Now().After(deadline) {
			b.Fatal("timed out opening")
		}
		app.Advance(16 * time.Millisecond)
		time.Sleep(5 * time.Millisecond)
	}
	if err := p.AddSubtitles(subPath); err != nil {
		b.Fatal(err)
	}
	tracks := p.Info().Tracks
	subID := tracks[len(tracks)-1].ID
	if err := p.SelectSubtitle(subID); err != nil {
		b.Fatal(err)
	}
	p.Seek(time.Second, Fast)
	app.Settle()

	b.ReportAllocs()
	for b.Loop() {
		p.updateCues()
	}
}

func BenchmarkGPUUpload1080p(b *testing.B) {
	const w, h = 1920, 1080
	sr := gpu.NewSoftwareRenderer(4, 4, gpu.FormatUndefined)
	g := &gpuPicture{dev: sr.Device(), kind: pipeline.GPUUpload}
	var err error
	if g.layout, err = g.dev.CreateBindGroupLayout(nil, []gpu.BindGroupLayoutEntry{
		{Binding: 0, Visibility: gpu.StageFragment, Type: gpu.BindingTexture},
		{Binding: 1, Visibility: gpu.StageFragment, Type: gpu.BindingTexture},
		{Binding: 2, Visibility: gpu.StageFragment, Type: gpu.BindingSampler},
		{Binding: 3, Visibility: gpu.StageFragment, Type: gpu.BindingUniform},
	}); err != nil {
		b.Fatal(err)
	}
	if g.sampler, err = g.dev.CreateSampler(nil, gpu.SamplerDesc{
		MinFilter: gpu.FilterLinear, MagFilter: gpu.FilterLinear,
		AddressU: gpu.AddressClampToEdge, AddressV: gpu.AddressClampToEdge,
	}); err != nil {
		b.Fatal(err)
	}
	if g.params, err = g.dev.CreateBuffer(nil, gpu.BufferDesc{Size: 64, Usage: gpu.UsageUniform | gpu.UsageCopyDst}); err != nil {
		b.Fatal(err)
	}
	defer g.drop()

	luma := make([]byte, w*h*2)
	chroma := make([]byte, w*(h/2)*2)
	f := &pipeline.Frame{
		GPU: &pipeline.GPUPicture{
			Kind: pipeline.GPUUpload, Width: w, Height: h, Deep: true,
			Planes: [2]pipeline.GPUPlane{
				{Pitch: uint32(w * 2), Data: luma},
				{Pitch: uint32(w * 2), Data: chroma},
			},
		},
	}
	// Warm up texture creation.
	im := g.upload(f)
	if im == nil {
		b.Fatal("upload failed")
	}
	im.close()

	b.SetBytes(int64(len(luma) + len(chroma)))
	b.ReportAllocs()
	for b.Loop() {
		im := g.upload(f)
		if im == nil {
			b.Fatal("upload failed")
		}
		im.close()
	}
}
