//go:build nsgowindow

package player

// The tests here check what View shows in a real window. They link the
// platform, which the player's other tests do not, as those drive the
// player from the test goroutine, so they run on their own:
//
//	GOFLAGS=-tags=nsgowindow go tool nsgo test -target macos -run Window ./player

import (
	"fmt"
	"image"
	"testing"
	"time"

	_ "github.com/nsgo-dev/nsgo"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"

	"github.com/nsgo-dev/nsgo-media/internal/pipeline"
)

// gpuView finds the GPU view under v.
func gpuView(v *nsgotest.View) *nsgotest.View {
	if v.Kind == nsgotest.KindGPU {
		return v
	}
	for _, c := range v.Children {
		if g := gpuView(c); g != nil {
			return g
		}
	}
	return nil
}

// On macOS, the view imports VideoToolbox's pixel buffers and shows the
// pixels the RGBA path converts (#40).
func TestWindowShowsPixelBuffers(t *testing.T) {
	if nsgotest.Target() != "macos" {
		t.Skip("checks VideoToolbox's pictures in a macOS window")
	}
	var p *Player
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		p = New(cx)
		p.openOutput = silent
		p.Open(fixture(t, "av.mkv"))
		return View{Player: p, Fit: Fill, TestID: "video", Style: core.Style{Width: core.Pt(320), Height: core.Pt(180)}}
	}, nsgotest.Size(320, 180))
	// on runs fn on the engine's goroutine.
	on := func(fn func()) {
		done := make(chan struct{})
		app.Post(func() { fn(); close(done) })
		app.Advance(16 * time.Millisecond)
		<-done
	}
	wait := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(16 * time.Millisecond) {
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
	wait("the source to open", func() bool { return p.State() == Paused })
	on(func() { p.Seek(400*time.Millisecond, Exact) })
	imported := func() bool {
		for s := range p.views {
			if g := s.gpu; g != nil && g.cur != nil && g.cur.frame.GPU.Kind == pipeline.GPUIOSurface {
				return true
			}
		}
		return false
	}
	var want *image.RGBA
	wait("an imported frame at the seek", func() bool {
		if p.Position() != 400*time.Millisecond || p.HardwareDevice() != "videotoolbox" || !imported() {
			return false
		}
		want, _ = p.Snapshot(0, 0)
		return want != nil
	})
	g := gpuView(app.Find("id:video"))
	if g == nil {
		t.Fatal("the view has no GPU view")
	}
	// The frame shows asynchronously: wait for its pixels.
	var wrong string
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		app.Advance(16 * time.Millisecond)
		got, err := app.GPUReadPixels(fmt.Sprintf("view:%d", g.ID))
		if err != nil {
			t.Fatal(err)
		}
		wrong = ""
		b := got.Bounds()
		// The middle of each color bar at the bottom of the test pattern,
		// away from edges, which the view filters as it scales.
		for _, x := range []int{13, 40, 67, 93, 120, 147} {
			y := 84
			w := want.RGBAAt(x, y)
			c := got.RGBAAt(b.Min.X+(2*x+1)*b.Dx()/320, b.Min.Y+(2*y+1)*b.Dy()/180)
			if d := max(absDiff(c.R, w.R), absDiff(c.G, w.G), absDiff(c.B, w.B)); d > 24 {
				wrong = fmt.Sprintf("pixel (%d, %d) is %v, the snapshot's %v", x, y, c, w)
				break
			}
		}
		if wrong == "" || time.Now().After(deadline) {
			break
		}
	}
	if wrong != "" {
		app.Screenshot("pixel-buffers")
		t.Fatal(wrong)
	}
	on(func() {
		if !imported() {
			wrong = "the view stopped importing pixel buffers"
		}
	})
	if wrong != "" {
		t.Fatal(wrong)
	}
}

func absDiff(a, b uint8) int { return max(int(a)-int(b), int(b)-int(a)) }
