package playback

import (
	"testing"
	"time"
)

func BenchmarkDanmakuLanes(b *testing.B) {
	const lanes = 16
	active := make([]shown, 0, 48)
	for i := range 36 {
		active = append(active, shown{
			n:     i,
			c:     Comment{At: time.Duration(i*150) * time.Millisecond, Mode: Scroll, Text: "comment"},
			lane:  i % lanes,
			width: 140,
		})
	}
	for i := range 6 {
		active = append(active, shown{
			n:    100 + i,
			c:    Comment{At: time.Duration(i*200) * time.Millisecond, Mode: Top, Text: "top"},
			lane: i,
		})
	}
	c := Comment{At: 8 * time.Second, Mode: Scroll, Text: "incoming"}

	b.Run("scrollLane", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if lane := scrollLane(active, c, 150, 1280, 8*time.Second, lanes); lane < 0 {
				b.Fatal("expected free lane")
			}
		}
	})
	b.Run("fixedLane", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if lane := fixedLane(active, Top, lanes); lane < 0 {
				b.Fatal("expected free lane")
			}
		}
	})
}

func TestDanmakuLanesParity(t *testing.T) {
	// Test both <=32 (stack path) and >32 (slice fallback) lane counts.
	for _, lanes := range []int{4, 16, 40} {
		active := make([]shown, lanes-1)
		for i := range lanes - 1 {
			active[i] = shown{
				n:     i,
				c:     Comment{At: 0, Mode: Scroll},
				lane:  i,
				width: 200,
			}
		}
		// At t=0, lanes 0..lanes-2 are occupied at start, so only lanes-1 is free.
		if got := scrollLane(active, Comment{At: 0, Mode: Scroll}, 200, 1000, 8*time.Second, lanes); got != lanes-1 {
			t.Fatalf("lanes=%d scrollLane = %d, want %d", lanes, got, lanes-1)
		}
		// Fill the last lane too -> should return -1.
		full := append(active, shown{n: lanes - 1, c: Comment{At: 0, Mode: Scroll}, lane: lanes - 1, width: 200})
		if got := scrollLane(full, Comment{At: 100 * time.Millisecond, Mode: Scroll}, 200, 1000, 8*time.Second, lanes); got != -1 {
			t.Fatalf("lanes=%d full scrollLane = %d, want -1", lanes, got)
		}
		// After enough time elapsed, lane 0 becomes free again.
		if got := scrollLane(full, Comment{At: 5 * time.Second, Mode: Scroll}, 100, 1000, 8*time.Second, lanes); got != 0 {
			t.Fatalf("lanes=%d later scrollLane = %d, want 0", lanes, got)
		}

		// Fixed lanes.
		fixed := make([]shown, lanes-1)
		for i := range lanes - 1 {
			fixed[i] = shown{n: i, c: Comment{At: time.Second, Mode: Bottom}, lane: i}
		}
		if got := fixedLane(fixed, Bottom, lanes); got != lanes-1 {
			t.Fatalf("lanes=%d fixedLane = %d, want %d", lanes, got, lanes-1)
		}
		if got := fixedLane(append(fixed, shown{c: Comment{Mode: Bottom}, lane: lanes - 1}), Bottom, lanes); got != -1 {
			t.Fatalf("lanes=%d full fixedLane = %d, want -1", lanes, got)
		}
	}
}
