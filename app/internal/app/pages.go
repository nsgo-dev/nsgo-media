package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"

	"github.com/nsgo-dev/nsgo-media/app/internal/plugin"
	"github.com/nsgo-dev/nsgo-media/app/locales"
)

// pageKind is what a page of sections is, for its loading and empty
// states.
type pageKind int

const (
	pageHome pageKind = iota
	pageBrowse
	pageSearch
)

// homePage is p's home, its first videos as the backdrop under its bar,
// after the videos of it the viewer may continue.
func (sh *shell) homePage(cx *core.Scope, p *plugin.Plugin) core.Node {
	plugins := []*plugin.Plugin{p}
	return sh.sectionsPage(cx, plugins, pageHome, func(p *plugin.Plugin, ctx context.Context, cursor string) (*plugin.Page, error) {
		return p.Home(ctx, plugin.PageParams{Cursor: cursor})
	}, func(cx *core.Scope) []section { return sh.continuing(cx, plugins) }, func(cx *core.Scope) core.Node {
		return state(stateQuiet, lucide.Inbox, locales.NothingHere(cx), locales.HomeEmpty(cx, p.Name()))
	}, 0, func(cx *core.Scope, ps pagers[*plugin.Page]) core.Node { return sh.featured(cx, p, ps[0]) })
}

// maxContinuing bounds the videos the home page offers to continue.
const maxContinuing = 10

// continuing is the videos of plugins played last that were left
// partway, as a section, while the plugins they came from show.
func (sh *shell) continuing(cx *core.Scope, shown []*plugin.Plugin) []section {
	sh.played.Get()
	if sh.recent == nil {
		return nil
	}
	byID := map[string]*plugin.Plugin{}
	for _, p := range shown {
		byID[p.Manifest.ID] = p
	}
	s := section{title: locales.ContinueWatching(cx)}
	for _, r := range sh.recent.List() {
		p := byID[r.Plugin]
		if p == nil || len(s.items) == maxContinuing {
			continue
		}
		if _, _, ok := sh.positions.Latest(videoKey(p, r.Video)); !ok {
			continue
		}
		var it plugin.Item
		if json.Unmarshal(r.Item, &it) == nil && it.ID == r.Video {
			s.items = append(s.items, entry{p: p, it: it})
		}
	}
	if len(s.items) == 0 {
		return nil
	}
	return []section{s}
}

// browsePage is a page of p's own, opened by its id, its route's n.
func (sh *shell) browsePage(cx *core.Scope, p *plugin.Plugin, id string, n int) core.Node {
	return sh.sectionsPage(cx, []*plugin.Plugin{p}, pageBrowse, func(p *plugin.Plugin, ctx context.Context, cursor string) (*plugin.Page, error) {
		return p.Browse(ctx, plugin.BrowseParams{ID: id, Cursor: cursor})
	}, nil, func(cx *core.Scope) core.Node {
		return state(stateQuiet, lucide.Inbox, locales.NothingHere(cx), locales.PageEmpty(cx))
	}, n, nil)
}

// pageLoading stands in for a page of kind while it loads.
func pageLoading(kind pageKind) core.Node {
	var children []core.Node
	switch kind {
	case pageHome:
		// The backdrop's place runs under the plugin's bar.
		return core.View{TestID: "page-loading", Class: "flex-1 gap-8 overflow-hidden", Children: []core.Node{
			backdropLoading(nil, nil),
			core.View{Class: "gap-8 px-7", Children: []core.Node{
				core.View{Class: "gap-3", Children: []core.Node{skeletonLine("w-44"), skeletonCards(4)}},
				core.View{Class: "gap-3", Children: []core.Node{skeletonLine("w-36"), skeletonCards(4)}},
			}},
		}}
	case pageSearch:
		children = []core.Node{core.View{Class: "gap-3", Children: []core.Node{skeletonLine("w-28"), skeletonCards(4)}}}
	default:
		children = []core.Node{skeletonCards(8)}
	}
	return core.View{TestID: "page-loading", Class: "flex-1 gap-8 overflow-hidden px-7 py-6", Children: children}
}

// retitle titles the page opened as n title when it has none.
func (sh *shell) retitle(n int, title string) {
	if title == "" || n == 0 {
		return
	}
	sh.eachStack(func(s []route) []route {
		i := slices.IndexFunc(s, func(r route) bool { return r.n == n })
		if i < 0 || s[i].title != "" {
			return s
		}
		s = slices.Clone(s)
		s[i].title = title
		return s
	})
}

// errorText is what the viewer reads of a plugin's error: the plugin's
// own message, else the app's.
func errorText(cx *core.Scope, err error) string {
	var pe *plugin.Error
	var ie *plugin.InvalidError
	switch {
	case errors.As(err, &pe):
		return pe.Message
	case errors.As(err, &ie):
		return locales.PluginInvalid(cx)
	case errors.Is(err, plugin.ErrBusy), errors.Is(err, plugin.ErrMemory), errors.Is(err, context.DeadlineExceeded):
		return locales.PluginStopped(cx)
	}
	return locales.PluginFailed(cx)
}

// failure fills a page with why a call of p failed, with what the
// viewer can do: sign in, set the plugin up, or try again.
func (sh *shell) failure(cx *core.Scope, p *plugin.Plugin, err error, retry func()) core.Node {
	msg := errorText(cx, err)
	switch {
	case errors.Is(err, plugin.ErrSignIn):
		a := sh.account(p)
		return state(stateAsk, lucide.LogIn, locales.SignInTo(cx, p.Name()), msg,
			ui.Button{TestID: "error-sign-in", Text: locales.SignIn(cx), Busy: a.busy.Get, OnPress: func() { sh.signIn(p) }})
	case errors.Is(err, plugin.ErrSetup):
		return state(stateAsk, lucide.FolderCog, locales.NeedsSetup(cx, p.Name()), msg,
			ui.Button{TestID: "error-settings", Text: locales.OpenSettings(cx), OnPress: func() { sh.openPlugin(p) }})
	case errors.Is(err, plugin.ErrUnavailable):
		return state(stateError, lucide.CircleAlert, locales.CouldNotAnswer(cx, p.Name()), msg)
	}
	return state(stateError, lucide.CircleAlert, locales.CouldNotAnswer(cx, p.Name()), msg, retryButton(cx, retry))
}

// fail tells the viewer in a toast why a call of p failed.
func (sh *shell) fail(cx *core.Scope, p *plugin.Plugin, err error) { sh.failAs(cx, p, "", err) }

// failAs tells the viewer in a toast what failed, title, and why, with
// what they can do; "" titles it with why.
func (sh *shell) failAs(cx *core.Scope, p *plugin.Plugin, title string, err error) {
	t := ui.ToastContent{ID: "error", Type: ui.ToastError, Title: errorText(cx, err)}
	if title != "" {
		t.Title, t.Description = title, t.Title
	}
	switch {
	case errors.Is(err, plugin.ErrSignIn):
		t.Action, t.OnAction = locales.SignIn(cx), func() { sh.signIn(p) }
	case errors.Is(err, plugin.ErrSetup):
		t.Action, t.OnAction = locales.OpenSettings(cx), func() { sh.openPlugin(p) }
	}
	sh.toaster.Show(t)
}

// clock writes seconds as m:ss or h:mm:ss.
func clock(seconds float64) string {
	s := int(seconds)
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}
