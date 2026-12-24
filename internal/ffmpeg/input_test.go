package ffmpeg

import (
	"bytes"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// stopSource reads a file in small pieces, so a packet takes several
// reads, and calls stop once, when a read reaches the offset at.
type stopSource struct {
	*bytes.Reader
	at   int64
	stop func() error
}

func (s *stopSource) Read(p []byte) (int, error) {
	pos := s.Reader.Size() - int64(s.Reader.Len())
	if s.stop != nil && pos >= s.at {
		stop := s.stop
		s.stop = nil
		if err := stop(); err != nil {
			return 0, err
		}
	}
	return s.Reader.Read(p[:min(len(p), 64)])
}

// readToEnd reads packets until an error, giving the first one's time.
func readToEnd(t *testing.T, in *Input) (first time.Duration, n int, err error) {
	t.Helper()
	pkt := NewPacket()
	defer pkt.Free()
	for {
		if err := in.Format.ReadPacket(pkt); err != nil {
			return first, n, err
		}
		if n == 0 {
			first = in.Format.Streams()[pkt.StreamIndex()].TimeBase().Duration(pkt.PTS())
		}
		n++
		pkt.Unref()
	}
}

// TestSeekAfterInterruptedRead interrupts a read within a packet, seeks and
// reads to the end, which must be the file's end and not the interrupt.
func TestSeekAfterInterruptedRead(t *testing.T) {
	mustLoad(t)
	open := func(t *testing.T, name string, at float64, stop func(*atomic.Bool) error) (*Input, *atomic.Bool) {
		t.Helper()
		data, err := os.ReadFile(fixture(t, name))
		if err != nil {
			t.Fatal(err)
		}
		interrupt := new(atomic.Bool)
		src := &stopSource{Reader: bytes.NewReader(data)}
		in, err := Open(name, src, interrupt)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(in.Close)
		// Back to the start, as opening may have read past the offset.
		if err := in.Format.Seek(-1, -1<<63, 0, 0, 0); err != nil {
			t.Fatal(err)
		}
		src.at = int64(float64(src.Size()) * at)
		src.stop = func() error { return stop(interrupt) }
		return in, interrupt
	}
	raise := func(interrupt *atomic.Bool) error { interrupt.Store(true); return nil }
	for _, name := range []string{"av.mkv", "dash-video.mp4"} {
		t.Run(name, func(t *testing.T) {
			for _, c := range []struct {
				at float64 // of the file
				to time.Duration
			}{
				{0.75, 0},
				{0.75, time.Second},
				// So short a way forward that FFmpeg reads on to it.
				{0.05, time.Second},
			} {
				to := c.to
				in, interrupt := open(t, name, c.at, raise)
				if _, _, err := readToEnd(t, in); !errors.Is(err, ErrExit) {
					t.Fatalf("the interrupted read gave %v, want ErrExit", err)
				}
				interrupt.Store(false)
				if !in.ClearInterrupt() || in.ClearInterrupt() {
					t.Error("ClearInterrupt does not report the interrupt once")
				}
				if err := in.Format.Seek(-1, -1<<63, to.Microseconds(), to.Microseconds(), 0); err != nil {
					t.Fatalf("seek to %v: %v", to, err)
				}
				first, n, err := readToEnd(t, in)
				if !IsEOF(err) || n < 20 {
					t.Errorf("interrupted at %v, after a seek to %v: %d packets, then %v, want the end of the file", c.at, to, n, err)
				}
				if first < to-200*time.Millisecond || first > to+200*time.Millisecond {
					t.Errorf("interrupted at %v, after a seek to %v the first packet is at %v", c.at, to, first)
				}
			}
		})
	}
	t.Run("a read error stays", func(t *testing.T) {
		broken := errors.New("broken")
		in, _ := open(t, "av.mkv", 0.75, func(*atomic.Bool) error { return broken })
		if _, _, err := readToEnd(t, in); err == nil || IsEOF(err) {
			t.Fatalf("the broken read gave %v", err)
		}
		if in.ClearInterrupt() {
			t.Error("ClearInterrupt reports an interrupt for a read error")
		}
		in.Format.Seek(-1, -1<<63, 0, 0, 0)
		if _, _, err := readToEnd(t, in); err == nil || IsEOF(err) || errors.Is(err, ErrExit) || in.ReadErr() != broken {
			t.Errorf("after the seek: %v, reader's %v, want the read error", err, in.ReadErr())
		}
	})
}
