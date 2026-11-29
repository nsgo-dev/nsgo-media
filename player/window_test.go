//go:build nsgowindow

package player

// The tests here check what View shows in a real window. They link the
// platform, which the player's other tests do not, as those drive the
// player from the test goroutine, so they run on their own:
//
//	GOFLAGS=-tags=nsgowindow go tool nsgo test -target macos -env NSGO_MEDIA_TESTDATA=$PWD/testdata -run Window ./player
//
// or -target ios_simulator, or -target ios with the clips copied into the
// test app's container, as testdata says.

import (
	"fmt"
	"image"
	"testing"
	"time"

	_ "github.com/nsgo-dev/nsgo"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/gpu"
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

// appleWindow skips the test but on macOS and iOS, whose views take
// pictures of kind: VideoToolbox's pixel buffers, which the simulator's
// VideoToolbox decodes into memory instead, or planes uploaded.
func appleWindow(t *testing.T, kind pipeline.GPUKind) {
	switch nsgotest.Target() {
	case "macos", "ios":
	case "ios_simulator":
		if kind == pipeline.GPUIOSurface {
			t.Skip("the simulator's VideoToolbox decodes into memory")
		}
	default:
		t.Skip("checks the GPU view in a macOS or iOS window")
	}
}

// windowPlayer plays clip in a 320×180-point view in a window, paused at
// 400 ms, once the GPU view shows the frame there as kind, P010 if deep,
// else NV12: a pixel buffer imported with VideoToolbox, or planes in
// memory uploaded with software decoding.
type windowPlayer struct {
	t    *testing.T
	app  *nsgotest.App
	p    *Player
	cx   *core.Scope
	want *image.RGBA // the snapshot at the frame
}

func openWindow(t *testing.T, clip string, kind pipeline.GPUKind, deep bool) *windowPlayer {
	w := &windowPlayer{t: t}
	device := "videotoolbox"
	var opts []Option
	if kind == pipeline.GPUUpload {
		device, opts = "", []Option{Software()}
	}
	w.app = nsgotest.Start(t, func(cx *core.Scope) core.Node {
		w.p, w.cx = New(cx, opts...), cx
		w.p.openOutput = silent
		w.p.Open(fixture(t, clip))
		return View{Player: w.p, Fit: Fill, TestID: "video", Style: core.Style{Width: core.Pt(320), Height: core.Pt(180)}}
	}, nsgotest.Size(320, 180))
	p := w.p
	w.wait("the source to open", func() bool { return p.State() == Paused })
	w.on(func() { p.Seek(400*time.Millisecond, Exact) })
	state := ""
	w.wait("the frame at the seek on the GPU", func() bool {
		if p.Position() != 400*time.Millisecond || p.HardwareDevice() != device {
			state = fmt.Sprintf("at %v on %q", p.Position(), p.HardwareDevice())
			return false
		}
		if g := w.gpu(); g == nil || !w.showing(kind, deep) {
			state = "the frame is in memory"
			if g != nil && g.cur != nil {
				state = fmt.Sprintf("the view shows a picture of kind %d, deep %v", g.cur.frame.GPU.Kind, g.cur.frame.GPU.Deep)
			}
			return false
		}
		w.want, _ = p.Snapshot(0, 0)
		return w.want != nil
	}, &state)
	return w
}

// on runs fn on the engine's goroutine.
func (w *windowPlayer) on(fn func()) {
	done := make(chan struct{})
	w.app.Post(func() { fn(); close(done) })
	w.app.Advance(16 * time.Millisecond)
	<-done
}

// wait waits for cond on the engine's goroutine, telling what it saw last
// when it times out.
func (w *windowPlayer) wait(what string, cond func() bool, last ...*string) {
	w.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(16 * time.Millisecond) {
		ok := false
		w.on(func() { ok = cond() })
		if ok {
			return
		}
		if time.Now().After(deadline) {
			if len(last) > 0 && *last[0] != "" {
				w.t.Fatalf("timed out waiting for %s: %s", what, *last[0])
			}
			w.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// gpu is the player's GPU view, on the engine's goroutine.
func (w *windowPlayer) gpu() *gpuPicture {
	for s := range w.p.views {
		if s.gpu != nil {
			return s.gpu
		}
	}
	return nil
}

// showing reports the GPU view showing a picture of kind, P010 if deep,
// on the engine's goroutine.
func (w *windowPlayer) showing(kind pipeline.GPUKind, deep bool) bool {
	g := w.gpu()
	return g != nil && g.cur != nil && g.cur.frame.GPU.Kind == kind && g.cur.frame.GPU.Deep == deep
}

// shows checks that the window shows the snapshot's pixels at points of
// the 160×90 source, waiting for them as frames present asynchronously.
func (w *windowPlayer) shows(name string, points [][2]int) {
	t := w.t
	t.Helper()
	g := gpuView(w.app.Find("id:video"))
	if g == nil {
		t.Fatal("the view has no GPU view")
	}
	var wrong string
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		w.app.Advance(16 * time.Millisecond)
		got, err := w.app.GPUReadPixels(fmt.Sprintf("view:%d", g.ID))
		if err != nil {
			t.Fatal(err)
		}
		wrong = ""
		b := got.Bounds()
		for _, pt := range points {
			x, y := pt[0], pt[1]
			want := w.want.RGBAAt(x, y)
			c := got.RGBAAt(b.Min.X+(2*x+1)*b.Dx()/320, b.Min.Y+(2*y+1)*b.Dy()/180)
			if d := max(absDiff(c.R, want.R), absDiff(c.G, want.G), absDiff(c.B, want.B)); d > 24 {
				wrong = fmt.Sprintf("pixel (%d, %d) is %v, the snapshot's %v", x, y, c, want)
				break
			}
		}
		if wrong == "" || time.Now().After(deadline) {
			break
		}
	}
	if wrong != "" {
		w.app.Screenshot(name)
		t.Fatal(wrong)
	}
}

// On macOS and iOS, the view imports VideoToolbox's pixel buffers and
// shows the pixels the RGBA path converts (#40, #63).
func TestWindowShowsPixelBuffers(t *testing.T) {
	appleWindow(t, pipeline.GPUIOSurface)
	w := openWindow(t, "av.mkv", pipeline.GPUIOSurface, false)
	// The middle of each color bar at the bottom of the test pattern,
	// away from edges, which the view filters as it scales.
	bars := [][2]int{{13, 84}, {40, 84}, {67, 84}, {93, 84}, {120, 84}, {147, 84}}
	w.shows("pixel-buffers", bars)
	// A step forward shows the next frame imported; a step back shows
	// the one before from memory, in the image above the GPU view.
	p := w.p
	w.on(p.StepForward)
	w.wait("the step forward", func() bool {
		if p.Position() != 440*time.Millisecond || !w.showing(pipeline.GPUIOSurface, false) {
			return false
		}
		w.want, _ = p.Snapshot(0, 0)
		return w.want != nil
	})
	w.shows("step-forward", bars)
	w.on(p.StepBackward)
	w.wait("the step back", func() bool {
		return p.Position() == 400*time.Millisecond && p.frame.Get().img != nil && w.gpu().cur == nil
	})
}

// Software decoding's HDR pictures upload to the GPU view from memory.
func TestWindowUploadsHDR(t *testing.T) {
	appleWindow(t, pipeline.GPUUpload)
	w := openWindow(t, "hdr10.mkv", pipeline.GPUUpload, true)
	w.checkHDR("hdr10-upload")
}

// HDR10's and HLG's P010 pixel buffers show on an extended linear sRGB
// surface where the display is in HDR, and tone-mapped as the snapshot is
// on an SDR one (#46, #63).
func TestWindowShowsHDR10(t *testing.T) { testWindowHDR(t, "hdr10.mkv") }
func TestWindowShowsHLG(t *testing.T)   { testWindowHDR(t, "hlg.mkv") }

func testWindowHDR(t *testing.T, clip string) {
	appleWindow(t, pipeline.GPUIOSurface)
	openWindow(t, clip, pipeline.GPUIOSurface, true).checkHDR(clip)
}

// checkHDR checks that the GPU view's surface is HDR where the display
// is, and on an SDR surface shows the snapshot's tone-mapped pixels.
func (w *windowPlayer) checkHDR(name string) {
	t := w.t
	var hdr bool
	var cs gpu.ColorSpace
	w.on(func() {
		hdr = w.cx.Env().Display().HDR
		cs = w.gpu().surfaceCS
	})
	t.Logf("the display is in HDR: %v; the surface's color space: %v", hdr, cs)
	if hdr {
		if cs != gpu.ColorSpaceExtendedLinearSRGB {
			t.Fatalf("the display is in HDR, but the surface's color space is %v", cs)
		}
		// The capture holds no HDR to compare.
		return
	}
	if cs == gpu.ColorSpaceExtendedLinearSRGB {
		t.Fatal("the display is in SDR, but the surface is HDR")
	}
	// The patches' middles: 203-nit or 75% white, the peak, black,
	// mid-gray and BT.2020 red.
	w.shows(name, [][2]int{{40, 22}, {120, 22}, {40, 67}, {100, 67}, {140, 67}})
}

func absDiff(a, b uint8) int { return max(int(a)-int(b), int(b)-int(a)) }
