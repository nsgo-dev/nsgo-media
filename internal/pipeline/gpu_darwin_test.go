package pipeline

import (
	"testing"
	"time"
)

// VideoToolbox's pictures go to the views as their CVPixelBuffers, and
// HDR pictures decoded in memory as planes to upload.
func TestVideoToolboxPixelBuffers(t *testing.T) {
	for _, c := range []struct {
		clip     string
		software bool
		kind     GPUKind
		deep     bool
	}{
		{"av.mkv", false, GPUIOSurface, false},
		{"hdr10.mkv", false, GPUIOSurface, true},
		{"hdr10.mkv", true, GPUUpload, true},
	} {
		name := c.clip
		if c.software {
			name += "/software"
		}
		t.Run(name, func(t *testing.T) {
			p := New(Options{OpenOutput: silent, Software: c.software})
			p.SetGPU(GPUIOSurface)
			if _, err := p.Open(fixture(t, c.clip)); err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			st := run(t, p, 3*time.Second, func(s Status) bool { return s.Frame != nil })
			if !c.software && p.HardwareDevice() != "videotoolbox" {
				t.Skipf("decoding on %q, not VideoToolbox", p.HardwareDevice())
			}
			pic := st.Frame.GPU
			if st.Frame.Image != nil || pic == nil || pic.Kind != c.kind || pic.Deep != c.deep {
				t.Fatalf("frame = %+v, picture %+v, want kind %d, deep %v", st.Frame, pic, c.kind, c.deep)
			}
			if pic.Width != 160 || pic.Height != 90 {
				t.Fatalf("picture is %d×%d", pic.Width, pic.Height)
			}
			if (pic.Handle != 0) != (c.kind == GPUIOSurface) {
				t.Errorf("handle = %#x", pic.Handle)
			}
			// Snapshots copy the pixel buffer to memory.
			snap, err := p.Snapshot(0, 0)
			if err != nil {
				t.Fatal(err)
			}
			if b := snap.Bounds(); b.Dx() != 160 || b.Dy() != 90 {
				t.Errorf("snapshot is %v", b)
			}
		})
	}
}
