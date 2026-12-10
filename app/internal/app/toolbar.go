package app

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/desktop"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"

	"github.com/nsgo-dev/nsgo-media/app/internal/plugin"
	"github.com/nsgo-dev/nsgo-media/app/locales"
)

// pluginBarHeight is the plugin bar's, which the system's window
// buttons center in.
const pluginBarHeight = 52

// railWidth is the sidebar's, unless the system's window buttons need
// more.
const railWidth = 72

// rail is the window's narrow sidebar: the system's window buttons, an
// icon for each enabled plugin, which shows its pages beside it, Open
// and, at the bottom, the settings. It moves the window as the title bar
// it replaces does.
func (sh *shell) rail(cx *core.Scope) core.Node {
	if desktop.IsAvailable(cx) {
		desktop.SetTitleBar(cx, desktop.TitleBarHidden, pluginBarHeight)
		if cx.Env().OS() == core.OSMacOS {
			// The traffic lights center in the sidebar.
			desktop.SetWindowControls(cx, desktop.WindowControls{TrafficLights: core.Point{X: 12, Y: 18}})
		}
	}
	cx.OnKey("mod+k", sh.startSearch)
	plugins := core.Each(sh.active, func(p *plugin.Plugin) *plugin.Plugin { return p }, func(cx *core.Scope, item func() *plugin.Plugin, _ func() int) core.Node {
		return sh.railItem(cx, item())
	})
	return core.View{
		TestID:  "rail",
		Role:    core.RoleTabList,
		Desktop: core.DesktopViewProps{WindowDrag: core.WindowDragOn},
		Class:   "shrink-0 items-center border-r border-border bg-chip/90 pb-3",
		StyleFunc: func() core.Style {
			w := core.Points(railWidth)
			if desktop.IsAvailable(cx) {
				w = max(w, desktop.TitleBar(cx).Left+4)
			}
			return core.Style{Width: core.Pt(w)}
		},
		Children: []core.Node{
			core.View{Class: "h-[52px] w-full"},
			core.View{Class: "w-full gap-1 pt-1", Children: []core.Node{plugins}},
			core.Show{When: func() bool { return len(sh.active()) > 0 }, Then: func(*core.Scope) core.Node {
				return core.View{Class: "my-2 h-px w-8 bg-border"}
			}},
			sh.railButton(cx, "rail-open", areaOpen, lucide.FolderOpen, locales.OpenPage, nil),
			core.View{Class: "flex-1"},
			sh.railButton(cx, "rail-settings", areaSettings, lucide.Settings, locales.Settings, func() bool { return len(sh.updates.Get()) > 0 }),
		},
	}
}

// railItem is a plugin's icon in the sidebar, marked while its pages
// show, with how many followed shows have new episodes.
func (sh *shell) railItem(cx *core.Scope, p *plugin.Plugin) core.Node {
	key, id := areaOf(p), p.Manifest.ID
	item := core.View{
		TestID: "rail-" + id, Role: core.RoleTab, Label: p.Name(),
		Selected: func() bool { return sh.area.Get() == key },
		OnPress:  func(core.PressEvent) { sh.show(key) },
		Desktop:  core.DesktopViewProps{WindowDrag: core.WindowDragOff},
		Class:    "group h-12 w-full items-center justify-center",
		Children: []core.Node{
			core.View{Class: "absolute top-3.5 left-0 hidden h-5 w-1 rounded-r-full bg-foreground group-selected:flex"},
			sh.badge(p, "size-10 rounded-xl opacity-80 shadow-sm group-hover:opacity-100 group-selected:opacity-100 group-selected:shadow-md", "size-5", "text-base"),
			core.Show{
				When: func() bool { return sh.news.Get()[p] > 0 },
				Then: func(cx *core.Scope) core.Node {
					return core.View{TestID: "rail-badge-" + id, Class: "absolute top-0.5 right-2.5 h-[18px] min-w-[18px] items-center justify-center rounded-full border-2 border-chip bg-accent px-1", Children: []core.Node{
						core.Text{ContentFunc: func() string { return strconv.Itoa(sh.news.Get()[p]) }, Class: "text-[10px] font-semibold text-white"},
					}}
				},
			},
		},
	}
	return ui.Tooltip{Text: p.Name(), Placement: core.PlaceRight, Trigger: item, Style: core.Style{Width: core.Pct(100)}}
}

// railButton shows an area of the app's own, such as the settings, with
// a dot while dot says so.
func (sh *shell) railButton(cx *core.Scope, testID, key string, icon func() *core.SVG, label func(*core.Scope) string, dot func() bool) core.Node {
	children := []core.Node{core.Icon{SVG: icon(), Class: "size-[18px] text-muted-foreground group-selected:text-foreground"}}
	if dot != nil {
		children = append(children, core.Show{When: dot, Then: func(*core.Scope) core.Node {
			return core.View{TestID: "updates-badge", Class: "absolute top-1.5 right-1.5 size-2 rounded-full bg-accent"}
		}})
	}
	button := core.View{
		TestID: testID, Role: core.RoleTab, LabelFunc: func() string { return label(cx) },
		Selected: func() bool { return sh.area.Get() == key },
		OnPress:  func(core.PressEvent) { sh.show(key) },
		Desktop:  core.DesktopViewProps{WindowDrag: core.WindowDragOff},
		Class:    "group h-11 w-full items-center justify-center",
		Children: []core.Node{core.View{
			Class:    "size-9 items-center justify-center rounded-lg group-hover:bg-foreground/[0.06] group-selected:bg-foreground/[0.08]",
			Children: children,
		}},
	}
	return ui.Tooltip{TextFunc: func() string { return label(cx) }, Placement: core.PlaceRight, Trigger: button, Style: core.Style{Width: core.Pct(100)}}
}

// pluginBar is the bar of the plugin showing, floating over its pages:
// its name, its pages, searching it, its account and its settings. It
// moves the window as a title bar does.
func (sh *shell) pluginBar(cx *core.Scope, p *plugin.Plugin) core.Node {
	key := areaOf(p)
	tab := func(testID, label string, r route, more ...core.Node) core.Node {
		return core.View{
			TestID: testID, Role: core.RoleTab, Label: label,
			Selected: func() bool {
				s := sh.stackOf(key).Get()[0]
				return s.kind == r.kind && s.id == r.id
			},
			OnPress: func(core.PressEvent) { sh.choose(r) },
			Desktop: core.DesktopViewProps{WindowDrag: core.WindowDragOff},
			Class:   "group h-7 flex-row items-center gap-1.5 rounded-md px-2.5 hover:bg-foreground/[0.04] selected:bg-foreground/[0.07]",
			Children: append([]core.Node{
				core.Text{Content: label, MaxLines: 1, Class: "text-[13px] font-medium text-muted-foreground group-selected:text-foreground"},
			}, more...),
		}
	}
	var tabs []core.Node
	if p.Has(plugin.ExportHome) {
		tabs = append(tabs, tab("tab-home", locales.Home(cx), route{kind: routeHome, plugin: p}))
	}
	if p.Has(plugin.ExportFollowing) {
		tabs = append(tabs, tab("tab-following", locales.Following(cx), route{kind: routeFollowing, plugin: p}, core.Show{
			When: func() bool { return sh.news.Get()[p] > 0 },
			Then: func(cx *core.Scope) core.Node {
				return core.View{TestID: "following-badge", Class: "rounded-full bg-accent px-1.5", Children: []core.Node{
					core.Text{ContentFunc: func() string { return strconv.Itoa(sh.news.Get()[p]) }, Class: "text-[10px] font-semibold text-white"},
				}}
			},
		}))
	}
	if p.Has(plugin.ExportBrowse) {
		for _, e := range p.Manifest.Navigation {
			label := p.Translate(e.Label)
			tabs = append(tabs, tab("tab-"+e.ID, label, route{kind: routeBrowse, plugin: p, id: e.ID, title: label}))
		}
	}
	children := []core.Node{
		core.Text{TestID: "plugin-name", Content: p.Name(), MaxLines: 1, Class: "text-[15px] font-semibold text-foreground"},
		core.View{TestID: "tabs", Role: core.RoleTabList, Class: "flex-row items-center gap-1", Style: core.Style{FlexShrink: core.Shrink(1)}, Children: tabs},
		core.View{Class: "flex-1"},
	}
	if p.Has(plugin.ExportSearch) {
		children = append(children, core.View{
			TestID: "bar-search", Role: core.RoleButton, Label: locales.SearchTitle(cx, p.Name()),
			Selected: func() bool { return sh.stackOf(key).Get()[0].kind == routeSearch },
			OnPress:  func(core.PressEvent) { sh.startSearch() },
			Desktop:  core.DesktopViewProps{WindowDrag: core.WindowDragOff},
			Class:    "group h-8 w-[220px] flex-row items-center gap-2 rounded-lg border border-border bg-background/80 px-2.5 hover:border-faint-ink selected:border-accent/60",
			Style:    core.Style{FlexShrink: core.Shrink(1)},
			Children: []core.Node{
				core.Icon{SVG: lucide.Search(), Class: "size-3.5 text-faint-ink group-selected:text-accent"},
				core.Text{Content: locales.SearchTitle(cx, p.Name()), MaxLines: 1, Class: "flex-1 text-xs text-faint-ink"},
				core.Text{Content: shortcutLabel(cx), Class: "rounded bg-chip px-1.5 py-0.5 text-[10px] font-medium text-faint-ink"},
			},
		})
	}
	if p.Has(plugin.ExportAccount) || p.Has(plugin.ExportSignIn) {
		children = append(children, sh.barAccount(cx, p))
	}
	children = append(children, core.View{
		TestID: "bar-settings", Role: core.RoleButton, Label: locales.Settings(cx),
		OnPress: func(core.PressEvent) { sh.openPlugin(p) },
		Desktop: core.DesktopViewProps{WindowDrag: core.WindowDragOff},
		Class:   "size-8 items-center justify-center rounded-lg hover:bg-foreground/[0.06]",
		Children: []core.Node{
			core.Icon{SVG: lucide.SlidersHorizontal(), Class: "size-4 text-muted-foreground"},
		},
	})
	return core.View{
		TestID:  "plugin-bar",
		Desktop: core.DesktopViewProps{WindowDrag: core.WindowDragOn},
		Class:   "absolute top-0 right-0 left-0 h-[52px] flex-row items-center gap-4 border-b border-border/60 bg-background/75 backdrop-blur-xl",
		StyleFunc: func() core.Style {
			right := core.Points(20)
			if desktop.IsAvailable(cx) {
				right = max(right, desktop.TitleBar(cx).Right+4)
			}
			return core.Style{Padding: core.Edges{Left: 20, Right: right}}
		},
		Children: children,
	}
}

// barAccount is the plugin's account in its bar: its avatar, whose menu
// signs out, or a button that signs in.
func (sh *shell) barAccount(cx *core.Scope, p *plugin.Plugin) core.Node {
	a := sh.account(p)
	return core.Dynamic(func(cx *core.Scope) core.Node {
		acc := a.who.Get()
		if acc == nil {
			if !p.Has(plugin.ExportSignIn) {
				return nil
			}
			return core.View{
				TestID: "bar-sign-in", Role: core.RoleButton, Label: locales.SignIn(cx),
				OnPress: func(core.PressEvent) { sh.signIn(p) },
				Desktop: core.DesktopViewProps{WindowDrag: core.WindowDragOff},
				Class:   "size-8 items-center justify-center rounded-full hover:bg-foreground/[0.06]",
				Children: []core.Node{core.Show{
					When: a.busy.Get,
					Then: func(*core.Scope) core.Node { return ui.Spinner{Size: 14} },
					Else: func(*core.Scope) core.Node {
						return core.Icon{SVG: lucide.LogIn(), Class: "size-4 text-muted-foreground"}
					},
				}},
			}
		}
		face := core.View{Class: "size-8 items-center justify-center rounded-full", Children: []core.Node{sh.avatar(cx, acc, "size-6")}}
		if !p.Has(plugin.ExportSignOut) {
			return core.View{TestID: "bar-account", Label: acc.Name, Desktop: core.DesktopViewProps{WindowDrag: core.WindowDragOff}, Children: []core.Node{face}}
		}
		return core.View{Desktop: core.DesktopViewProps{WindowDrag: core.WindowDragOff}, Children: []core.Node{ui.Menu{
			TestID:  "bar-account",
			Label:   acc.Name,
			Trigger: ui.Button{Label: acc.Name},
			Face:    face,
			Align:   core.AlignEnd,
			Children: []core.Node{
				ui.MenuItem{Text: acc.Name, Disabled: func() bool { return true }},
				ui.MenuSeparator{},
				ui.MenuItem{TestID: "bar-sign-out", Text: locales.SignOut(cx), Icon: lucide.LogOut, OnSelect: func() { sh.signOut(p) }},
			},
		}}}
	})
}

// shortcutLabel is how the search shortcut reads on the system.
func shortcutLabel(cx *core.Scope) string {
	if cx.Env().OS() == core.OSMacOS {
		return "⌘K"
	}
	return "Ctrl K"
}

// subpageBar is the bar of a page opened over another: back to the page
// before, and its title.
func (sh *shell) subpageBar(cx *core.Scope, title func() string) core.Node {
	return core.View{Class: "h-11 flex-row items-center gap-2 border-b border-border px-5", Children: []core.Node{
		backButton(cx, sh.back),
		core.Text{TestID: "page-title", ContentFunc: title, MaxLines: 1, Class: "flex-1 text-[14px] font-semibold text-foreground"},
	}}
}

// backButton goes back to the page before.
func backButton(cx *core.Scope, back func()) core.Node {
	return core.View{
		TestID: "page-back", Role: core.RoleButton, Label: locales.Back(cx), OnPress: func(core.PressEvent) { back() },
		Class:    "size-7 items-center justify-center rounded-md hover:bg-surface-hover",
		Children: []core.Node{core.Icon{SVG: lucide.ChevronLeft(), Class: "size-[18px] text-muted-foreground"}},
	}
}

// markColors are the colors of the plugins without one of their own,
// chosen by their ids, as their settings tiles are.
var markColors = []uint32{0xe8553a, 0x16a88e, 0xf0a800, 0x3f6fe0, 0x8b5cf6}

// markColor is p's color: its manifest's, else one by its id.
func markColor(p *plugin.Plugin) uint32 {
	if c := p.Manifest.Color; c != "" {
		if v, err := strconv.ParseUint(strings.TrimPrefix(c, "#"), 16, 32); err == nil {
			return uint32(v)
		}
	}
	h := uint32(0)
	for _, r := range p.Manifest.ID {
		h = h*31 + uint32(r)
	}
	return markColors[h%uint32(len(markColors))]
}

// lighter mixes c a quarter toward white, the top of a mark's gradient.
func lighter(c uint32) uint32 {
	mix := func(v uint32) uint32 { return v + (255-v)/4 }
	return mix(c>>16&0xff)<<16 | mix(c>>8&0xff)<<8 | mix(c&0xff)
}

// mark is the SVG of p's icon, parsed once, nil for none or one the app
// cannot read.
func (sh *shell) mark(p *plugin.Plugin) *core.SVG {
	if svg, ok := sh.marks[p]; ok {
		return svg
	}
	var svg *core.SVG
	if len(p.Icon) > 0 {
		svg, _ = core.ParseSVG(p.Icon)
	}
	sh.marks[p] = svg
	return svg
}

// badge is p's mark in a box of classes: its icon, of icon's size, white
// on its color, or else its initial, of text's size.
func (sh *shell) badge(p *plugin.Plugin, box, icon, text string) core.Node {
	c := markColor(p)
	var child core.Node
	if svg := sh.mark(p); svg != nil {
		child = core.Icon{SVG: svg, Class: icon + " text-white"}
	} else {
		initial := "?"
		if r := []rune(strings.TrimSpace(p.Name())); len(r) > 0 {
			initial = strings.ToUpper(string(r[0]))
		}
		child = core.Text{Content: initial, Class: "font-bold text-white " + text}
	}
	return core.View{
		TestID:   "source-" + p.Manifest.ID,
		Label:    p.Name(),
		Class:    fmt.Sprintf("items-center justify-center bg-linear-to-br from-[#%06x] to-[#%06x] %s", lighter(c), c, box),
		Children: []core.Node{child},
	}
}

// smallBadge is p's mark in a line of text, as the player's title shows
// it.
func (sh *shell) smallBadge(p *plugin.Plugin) core.Node {
	return sh.badge(p, "size-4 rounded", "size-2.5", "text-[9px]")
}
