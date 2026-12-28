package player

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"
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
