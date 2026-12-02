package app

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/i18n"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"

	"github.com/nsgo-dev/nsgo-media/app/internal/plugin"
	"github.com/nsgo-dev/nsgo-media/app/locales"
)

// videoPage shows a video's details under its picture, its parts and
// related videos, and plays its parts.
func (sh *shell) videoPage(cx *core.Scope, r route) core.Node {
	p, id := r.plugin, r.id
	video := core.NewSignal[*plugin.Video](cx, nil)
	failed := core.NewSignalFunc[error](cx, nil, nil)
	ctx := cx.Context()
	load := func() {
		failed.Set(nil)
		call(cx, ctx, func(ctx context.Context) (*plugin.Video, error) { return p.Video(ctx, plugin.VideoParams{ID: id}) }, func(v *plugin.Video, err error) {
			if err != nil {
				failed.Set(err)
				return
			}
			sh.retitle(r.n, v.Title)
			video.Set(v)
		})
	}
	epoch := sh.account(p).epoch
	cx.Effect(func() {
		epoch.Get()
		cx.Untrack(load)
	})
	return core.Dynamic(func(cx *core.Scope) core.Node {
		if err := failed.Get(); err != nil {
			var shown core.Node
			if errors.Is(err, plugin.ErrUnavailable) {
				shown = state(stateQuiet, lucide.VideoOff, errorText(cx, err), locales.CannotBePlayed(cx, p.Name()),
					ui.Button{TestID: "unavailable-back", Text: locales.Back(cx), Variant: ui.ButtonOutline, OnPress: sh.back})
			} else {
				shown = sh.failure(cx, p, err, load)
			}
			return belowBar(core.View{Style: core.Style{FlexGrow: 1, FlexShrink: 1}, Children: []core.Node{
				sh.subpageBar(cx, func() string { return r.title }),
				shown,
			}})
		}
		v := video.Get()
		if v == nil {
			return videoLoading(cx, sh.back)
		}
		return sh.videoDetails(cx, p, v)
	})
}

// videoLoading stands in for a video's page while it loads.
func videoLoading(cx *core.Scope, back func()) core.Node {
	parts := []core.Node{}
	for range 3 {
		parts = append(parts, core.View{Class: "h-14 w-[290px] rounded-xl bg-chip"})
	}
	return core.View{TestID: "page-loading", Class: "flex-1 gap-7 overflow-hidden", Children: []core.Node{
		backdropLoading(cx, back),
		core.View{Class: "flex-row gap-3 px-7", Children: parts},
	}}
}

// resume is where a video was left: its part and the position in it.
type resume struct {
	part int
	at   time.Duration
}

// resumeOf is where the viewer left v, the part last played, from the
// resume positions kept.
func (sh *shell) resumeOf(p *plugin.Plugin, v *plugin.Video) (resume, bool) {
	sh.played.Get()
	if sh.positions == nil {
		return resume{}, false
	}
	key, at, ok := sh.positions.Latest(videoKey(p, v.ID))
	if !ok {
		return resume{}, false
	}
	for i := range v.Parts {
		if partKey(p, v, i) == key {
			return resume{part: i, at: at}, true
		}
	}
	return resume{}, false
}

func (sh *shell) videoDetails(cx *core.Scope, p *plugin.Plugin, v *plugin.Video) core.Node {
	play := func() { sh.playVideo(p, v) }
	var meta []string
	if v.Published != nil {
		meta = append(meta, i18n.FormatDate(i18n.Language(cx), v.Published.Local(), i18n.DateOptions{Date: i18n.MediumStyle}))
	}
	if v.Duration > 0 {
		meta = append(meta, clock(v.Duration))
	}
	switch {
	case v.Show != nil:
		meta = append(meta, locales.EpisodesCount(cx, len(v.Parts)))
	case len(v.Parts) > 1:
		meta = append(meta, locales.PartsCount(cx, len(v.Parts)))
	}
	var lead []core.Node
	if v.Uploader != nil {
		up := *v.Uploader
		lead = append(lead, core.View{
			TestID: "uploader", Role: core.RoleButton, Label: up.Title, OnPress: func(core.PressEvent) { sh.openItem(p, up) },
			Class: "flex-row items-center gap-2 rounded-full border border-white/20 bg-white/15 py-1 pr-3 pl-1 backdrop-blur-xl hover:bg-white/25",
			Children: []core.Node{
				sh.cover(cx, up.Image, "size-6 rounded-full bg-white/20"),
				core.Text{Content: up.Title, MaxLines: 1, Class: "text-[13px] font-medium text-white"},
			},
		})
	}

	actions := core.Dynamic(func(cx *core.Scope) core.Node {
		r, resumable := sh.resumeOf(p, v)
		label := locales.Play(cx)
		if resumable && v.Part == "" {
			if len(v.Parts) > 1 {
				label = locales.ResumePartAt(cx, r.part+1, clock(r.at.Seconds()))
			} else {
				label = locales.ResumeAt(cx, clock(r.at.Seconds()))
			}
		}
		next := nextEpisode(v)
		if next >= 0 {
			label = locales.WatchEpisode(cx, next+1)
		}
		buttons := []core.Node{heroButton("play-video", label, lucide.Play, true, nil, play)}
		if resumable && v.Part == "" && next < 0 {
			buttons = append(buttons, heroButton("play-from-start", locales.PlayFromStart(cx), lucide.RotateCcw, false, nil,
				func() { sh.play(p, v, r.part, 0, true) }))
		}
		return core.View{Class: "flex-row items-center gap-2", Children: buttons}
	})
	row := []core.Node{actions}
	if v.Show != nil && p.Has(plugin.ExportFollow) {
		row = append(row, sh.followButton(cx, p, v.Show))
	}

	info := []core.Node{
		backdropTitle("page-title", v.Title),
		backdropLine(lead, meta),
	}
	if v.Description != "" {
		expanded := core.NewSignal(cx, false)
		info = append(info,
			core.Dynamic(func(cx *core.Scope) core.Node {
				lines := 2
				if expanded.Get() {
					lines = 0
				}
				return core.Text{TestID: "description", Content: v.Description, Selectable: core.SelectableOn, MaxLines: lines,
					Class: "text-[13px] leading-relaxed text-white/80"}
			}),
			core.Show{
				When: func() bool { return !expanded.Get() && len(v.Description) > 120 },
				Then: func(cx *core.Scope) core.Node {
					return core.Text{TestID: "description-more", Content: locales.More(cx), Class: "text-[13px] font-medium text-white",
						Role: core.RoleButton, OnPress: func(core.PressEvent) { expanded.Set(true) }}
				},
			},
		)
	}
	info = append(info, core.View{Class: "flex-row flex-wrap items-center gap-2 pt-2", Children: row})
	picture := core.View{
		TestID: "video-picture", Role: core.RoleButton, Label: locales.Play(cx), OnPress: func(core.PressEvent) { play() },
		Class:    "absolute inset-0",
		Children: []core.Node{sh.cover(cx, v.Image, "absolute inset-0")},
	}
	children := []core.Node{sh.backdrop(cx, picture, sh.back, info)}
	var below []core.Node
	if len(v.Parts) > 1 {
		var parts []core.Node
		for i, pt := range v.Parts {
			parts = append(parts, sh.partRow(cx, p, v, i, pt))
		}
		title := locales.Parts(cx)
		if v.Show != nil {
			title = locales.Episodes(cx)
		}
		below = append(below, core.View{Class: "gap-3", Children: []core.Node{
			sectionHeader(cx, title, "", nil),
			core.View{Class: "flex-row flex-wrap gap-3", Children: parts},
		}})
	}
	if len(v.Related) > 0 {
		s := section{title: locales.Related(cx)}
		for _, it := range v.Related {
			s.items = append(s.items, entry{p: p, it: it})
		}
		below = append(below, sh.section(cx, s))
	}
	if len(below) > 0 {
		children = append(children, core.View{Style: core.Style{Padding: core.Edges{Left: 28, Right: 28}, Gap: 28}, Children: below})
	}
	return ui.ScrollView{
		TestID:       "video-page",
		Style:        core.Style{FlexGrow: 1, FlexShrink: 1},
		ContentStyle: core.Style{Padding: core.Edges{Bottom: 24}, Gap: 8},
		Children:     children,
	}
}

// clamp is the lines a description shows.
func clamp(expanded bool) int {
	if expanded {
		return 0
	}
	return 3
}

// partRow is a part of v: its number, title and length, marked when it
// is the part last played, and how far the viewer got in it.
func (sh *shell) partRow(cx *core.Scope, p *plugin.Plugin, v *plugin.Video, i int, pt plugin.Part) core.Node {
	current := func() bool {
		r, ok := sh.resumeOf(p, v)
		return ok && r.part == i
	}
	length := ""
	if pt.Duration > 0 {
		length = clock(pt.Duration)
	}
	text := []core.Node{core.Text{Content: pt.Title, MaxLines: 1, Class: "text-[13px] font-medium text-foreground"}}
	if length != "" {
		text = append(text, core.Text{Content: length, Class: "text-xs text-muted-foreground group-selected:text-accent"})
	}
	number, label := episodeLabels(cx, v, i)
	return core.View{
		TestID: "part-" + strconv.Itoa(i+1), Role: core.RoleButton, Label: label,
		OnPress:  func(core.PressEvent) { sh.play(p, v, i, 0, false) },
		Selected: current,
		Class:    "group h-14 w-[290px] flex-row items-center gap-3 overflow-hidden rounded-xl border border-border bg-background px-3 hover:bg-surface-hover selected:border-accent/50 selected:bg-accent/[0.06]",
		Children: []core.Node{
			core.View{Class: "h-7 min-w-9 items-center justify-center rounded-lg bg-chip px-1.5 group-selected:bg-accent", Children: []core.Node{
				core.Text{Content: number, Class: "text-xs font-semibold text-muted-foreground group-selected:text-white"},
			}},
			core.View{Class: "flex-1 gap-0.5", Style: core.Style{FlexShrink: 1}, Children: text},
			core.Show{When: current, Then: func(*core.Scope) core.Node {
				return core.Icon{SVG: lucide.AudioLines(), Class: "size-4 text-accent"}
			}},
			bar("h-[3px]", func() float64 {
				sh.played.Get()
				if sh.positions == nil || pt.Duration <= 0 {
					return 0
				}
				at, ok := sh.positions.Get(partKey(p, v, i))
				if !ok {
					return 0
				}
				return at.Seconds() / pt.Duration
			}),
		},
	}
}

// firstPart is the index of the part the plugin names, else the first.
func firstPart(v *plugin.Video) int {
	for i, pt := range v.Parts {
		if pt.ID == v.Part {
			return i
		}
	}
	return 0
}
