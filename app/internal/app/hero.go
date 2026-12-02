package app

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"

	"github.com/nsgo-dev/nsgo-media/app/internal/plugin"
	"github.com/nsgo-dev/nsgo-media/app/locales"
)

// A backdrop is a video's picture filling the top of a page, under the
// plugin's bar, with the video's title and what to play over it, as the
// home and video pages show.

// backdropHeight is a backdrop's least height.
const backdropHeight = 468

// maxFeatured bounds the videos the home's backdrop turns through, and
// featuredEvery is how long each shows.
const (
	maxFeatured   = 5
	featuredEvery = 8 * time.Second
)

// backdrop is a picture under text: over the picture, darkened toward
// the text, sits info, the title first, and at the bottom it fades into
// the page. back, when set, goes back to the page before; more goes over
// the picture, as the dots choosing the video shown.
func (sh *shell) backdrop(cx *core.Scope, picture core.Node, back func(), info []core.Node, more ...core.Node) core.Node {
	children := []core.Node{
		picture,
		core.View{Class: "absolute inset-0 bg-linear-to-r from-black/80 via-black/35 to-black/0"},
		core.View{Class: "absolute right-0 bottom-0 left-0 h-16 bg-linear-to-t from-background to-background/0"},
	}
	if back != nil {
		children = append(children, core.View{
			TestID: "page-back", Role: core.RoleButton, Label: locales.Back(cx), OnPress: func(core.PressEvent) { back() },
			Class:    "absolute top-[68px] left-7 size-9 items-center justify-center rounded-full border border-white/25 bg-black/25 backdrop-blur-xl hover:bg-black/40",
			Children: []core.Node{core.Icon{SVG: lucide.ChevronLeft(), Class: "size-5 text-white"}},
		})
	}
	children = append(children, core.View{Class: "max-w-[580px] gap-3", Children: info})
	children = append(children, more...)
	return core.View{
		TestID:   "backdrop",
		Class:    "justify-end overflow-hidden bg-zinc-900 px-7 pt-[128px] pb-20",
		Style:    core.Style{MinHeight: core.Pt(backdropHeight)},
		Children: children,
	}
}

// backdropTitle is a backdrop's title.
func backdropTitle(testID, title string) core.Node {
	return core.Text{TestID: testID, Content: title, MaxLines: 2, Class: "text-[32px] leading-tight font-bold text-white"}
}

// backdropLine is a backdrop's line under its title, of its meta, as a
// date and a length.
func backdropLine(lead []core.Node, meta []string) core.Node {
	children := slices.Clone(lead)
	if len(meta) > 0 {
		children = append(children, core.Text{Content: strings.Join(meta, " · "), MaxLines: 1, Class: "text-[13px] text-white/75"})
	}
	return core.View{Class: "flex-row flex-wrap items-center gap-3", Children: children}
}

// backdropLoading stands in for a backdrop while its page loads.
func backdropLoading(cx *core.Scope, back func()) core.Node {
	children := []core.Node{
		core.View{Class: "h-9 w-3/4 rounded-lg bg-skeleton"},
		core.View{Class: "h-4 w-40 rounded bg-skeleton"},
		core.View{Class: "h-10 w-48 rounded-xl bg-skeleton"},
	}
	var nodes []core.Node
	if back != nil {
		nodes = append(nodes, core.View{Class: "absolute top-[68px] left-7", Children: []core.Node{backButton(cx, back)}})
	}
	nodes = append(nodes, core.View{Class: "max-w-[580px] gap-3", Children: children})
	return core.View{Class: "justify-end bg-chip px-7 pt-[128px] pb-20", Style: core.Style{MinHeight: core.Pt(backdropHeight)}, Children: nodes}
}

// heroButton is a button over a backdrop: light for what plays, else of
// frosted glass. busy, when set, spins in place of its icon.
func heroButton(testID, text string, icon func() *core.SVG, light bool, busy func() bool, press func()) core.Node {
	_, ink := heroLook(light)
	if busy == nil {
		busy = func() bool { return false }
	}
	lead := core.Show{
		When: busy,
		Then: func(*core.Scope) core.Node { return ui.Spinner{Size: 16} },
		Else: func(*core.Scope) core.Node {
			if icon == nil {
				return nil
			}
			return core.Icon{SVG: icon(), Class: "size-4 " + ink}
		},
	}
	face := heroFace(text, lead, light)
	face.TestID, face.Role, face.Label = testID, core.RoleButton, text
	face.OnPress = func(core.PressEvent) {
		if !busy() {
			press()
		}
	}
	return face
}

// heroFace is the look of a button over a backdrop, as heroButton's:
// lead, such as its icon, then its text.
func heroFace(text string, lead core.Node, light bool) core.View {
	box, ink := heroLook(light)
	return core.View{
		Class: "h-10 flex-row items-center justify-center gap-1.5 rounded-xl px-5 " + box,
		Children: []core.Node{
			lead,
			core.Text{Content: text, MaxLines: 1, Class: "text-sm font-semibold " + ink},
		},
	}
}

// heroLook is the box's and the ink's classes of a button over a
// backdrop: light, or of frosted glass.
func heroLook(light bool) (box, ink string) {
	if light {
		return "bg-white shadow-lg hover:bg-zinc-100", "text-zinc-900"
	}
	return "border border-white/25 bg-white/15 backdrop-blur-xl hover:bg-white/25", "text-white"
}

// featured is the home's backdrop: the first videos with a picture of
// the first section pg answered, turning, each played or opened from it.
// Without them it only keeps the page below the plugin's bar.
func (sh *shell) featured(cx *core.Scope, p *plugin.Plugin, pg *pager[*plugin.Page]) core.Node {
	items := core.NewSignalFunc[[]plugin.Item](cx, nil, nil)
	cx.Effect(func() {
		pages := pg.pages.Get()
		var found []plugin.Item
		if len(pages) > 0 {
			for _, s := range pages[0].Sections {
				for _, it := range s.Items {
					if it.Kind == plugin.KindVideo && it.Image != nil && len(found) < maxFeatured {
						found = append(found, it)
					}
				}
				if len(s.Items) > 0 {
					break
				}
			}
		}
		cx.Untrack(func() {
			if !slices.EqualFunc(found, items.GetUntracked(), func(a, b plugin.Item) bool { return a.ID == b.ID }) {
				items.Set(found)
			}
		})
	})
	shown := core.NewSignal(cx, 0)
	stop := func() bool { return false }
	var turn func()
	turn = func() {
		stop()
		stop = cx.AfterFunc(featuredEvery, func() {
			if n := len(items.GetUntracked()); n > 1 {
				shown.Set((shown.GetUntracked() + 1) % n)
			}
			turn()
		})
	}
	turn()
	cx.Cleanup(func() { stop() })
	return core.Dynamic(func(cx *core.Scope) core.Node {
		list := items.Get()
		if len(list) == 0 {
			return core.View{Style: core.Style{Height: core.Pt(pluginBarHeight)}}
		}
		return core.Dynamic(func(cx *core.Scope) core.Node {
			i := min(shown.Get(), len(list)-1)
			it := list[i]
			var dots []core.Node
			if len(list) > 1 {
				for j := range list {
					dots = append(dots, core.View{
						TestID: "featured-" + strconv.Itoa(j), Role: core.RoleButton, Label: list[j].Title, Selected: func() bool { return j == i },
						OnPress: func(core.PressEvent) { shown.Set(j); turn() },
						Class:   "h-1.5 w-1.5 rounded-full bg-white/45 selected:w-5 selected:bg-white",
					})
				}
			}
			var meta []string
			if it.Subtitle != "" {
				meta = append(meta, it.Subtitle)
			}
			if it.Duration > 0 {
				meta = append(meta, clock(it.Duration))
			}
			busy := core.NewSignal(cx, false)
			info := []core.Node{
				backdropTitle("featured-title", it.Title),
				backdropLine(nil, meta),
				core.View{Class: "flex-row items-center gap-2 pt-2", Children: []core.Node{
					heroButton("featured-play", locales.Play(cx), lucide.Play, true, busy.Get, func() { sh.playItem(cx, p, it, busy) }),
					heroButton("featured-details", locales.Details(cx), lucide.Info, false, nil, func() { sh.openItem(p, it) }),
				}},
			}
			return sh.backdrop(cx, sh.cover(cx, it.Image, "absolute inset-0"), nil, info,
				core.View{TestID: "featured-dots", Class: "absolute right-7 bottom-20 flex-row items-center gap-1.5", Children: dots})
		})
	})
}

// playItem plays the video it names as its page's Play does, busy while
// the plugin answers what it is.
func (sh *shell) playItem(cx *core.Scope, p *plugin.Plugin, it plugin.Item, busy *core.Signal[bool]) {
	busy.Set(true)
	call(cx, sh.ctx, func(ctx context.Context) (*plugin.Video, error) { return p.Video(ctx, plugin.VideoParams{ID: it.ID}) }, func(v *plugin.Video, err error) {
		busy.Set(false)
		if err != nil {
			sh.fail(cx, p, err)
			return
		}
		sh.playVideo(p, v)
	})
}

// playVideo plays v as its page's Play does: the episode after the last
// watched, else where it was left, else the part the plugin names.
func (sh *shell) playVideo(p *plugin.Plugin, v *plugin.Video) {
	if len(v.Parts) == 0 {
		return
	}
	if n := nextEpisode(v); n >= 0 {
		sh.play(p, v, n, 0, false)
		return
	}
	if v.Part == "" {
		var r resume
		var ok bool
		sh.cx.Untrack(func() { r, ok = sh.resumeOf(p, v) })
		if ok {
			sh.play(p, v, r.part, r.at, false)
			return
		}
	}
	sh.play(p, v, firstPart(v), 0, false)
}
