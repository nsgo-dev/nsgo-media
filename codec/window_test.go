//go:build nsgowindow

package codec

// The test here draws hardware frames in a real window's gpu.View. It links
// the platform, which the package's other tests do not, so it runs on its
// own:
//
//	GOFLAGS=-tags=nsgowindow go tool nsgo test -target macos -run Window ./codec
//
// or -target linux or windows.

import (
	"errors"
	"fmt"
	"testing"
	"time"

	_ "github.com/nsgo-dev/nsgo"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/gpu"
	"github.com/nsgo-dev/nsgo/nsgotest"
)

func TestMain(m *testing.M) { nsgotest.Main(m) }

// Hardware frames imported into a gpu.View show in its window.
func TestWindowDrawsHardwareFrames(t *testing.T) {
	if nsgotest.Target() == "" {
		t.Skip("draws in a platform's window")
	}
	const w, h = 320, 192
	d := hardwareDecoder(t, 2)
	var dev *gpu.Device
	var failed error
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return gpu.View(cx, gpu.ViewProps{
			OnReady: func(ready *gpu.Device) { dev = ready },
			OnError: func(err gpu.Error) { failed = errors.Join(failed, err) },
			Style:   core.Style{Width: core.Pt(w), Height: core.Pt(h)},
			TestID:  "video",
		})
	}, nsgotest.Size(w, h))
	// on runs fn on the engine's goroutine, which owns the device.
	on := func(fn func()) {
		done := make(chan struct{})
		app.Post(func() { fn(); close(done) })
		app.Advance(16 * time.Millisecond)
		<-done
	}
	wait := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(16 * time.Millisecond) {
			ok := false
			on(func() { ok = cond() })
			if ok {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	wait("the GPU device", func() bool { return dev != nil })

	var draw *sampleDrawer
	var err error
	on(func() { draw, err = newSampleDrawer(dev) })
	if err != nil {
		t.Fatal(err)
	}
	var shown *HardwareFrame // on the surface until the next is
	for i := range 4 {
		p := pcmPicture{mbw: w / 16, mbh: h / 16, quarters: true, seed: i * 10}
		f, err := d.DecodeHardware(p.unit())
		if err != nil {
			t.Fatal(err)
		}
		var planes [2]*gpu.Texture
		var fence *gpu.FrameFence
		on(func() { planes, fence, err = draw.draw(f) })
		if err != nil {
			t.Fatal(err)
		}
		wait("the GPU to draw", fence.Signaled)
		on(func() {
			planes[0].Close()
			planes[1].Close()
			err = failed
		})
		if err != nil {
			refused(t, i, err)
		}
		if shown != nil {
			shown.Release()
		}
		shown = f

		// The window presents asynchronously, in its own color space.
		wrong := ""
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			app.Advance(16 * time.Millisecond)
			img, err := app.GPUReadPixels("id:video")
			if err != nil {
				t.Fatal(err)
			}
			wrong = ""
			b := img.Bounds()
			for _, pt := range [][2]int{{80, 48}, {240, 48}, {80, 144}, {240, 144}} {
				c := img.RGBAAt(b.Min.X+pt[0]*b.Dx()/w, b.Min.Y+pt[1]*b.Dy()/h)
				got := [3]byte{c.R, c.G, c.B}
				want := [3]byte{p.luma(pt[0], pt[1]), p.chroma(0, pt[0]/2, pt[1]/2), p.chroma(1, pt[0]/2, pt[1]/2)}
				for k := range got {
					if d := int(got[k]) - int(want[k]); max(d, -d) > 24 {
						wrong = fmt.Sprintf("picture %d at %v shows %v, want %v", i, pt, got, want)
					}
				}
			}
			if wrong == "" || time.Now().After(deadline) {
				break
			}
		}
		if wrong != "" {
			app.Screenshot("hardware-frame")
			t.Fatal(wrong)
		}
	}
	shown.Release()
}
