package app

import "github.com/nsgo-dev/nsgo/core"

// theme is the app's look: NSGo's theme with the app's coral accent and
// the few roles its pages add, which classes name (bg-skeleton,
// text-accent-ink).
func theme() *core.Theme {
	t := core.DefaultTheme()
	t.Light.Accent, t.Light.AccentHover, t.Light.AccentPressed = core.RGB(0xe8553a), core.RGB(0xd94a30), core.RGB(0xc8442b)
	t.Light.Focus, t.Light.Selection = core.RGBA(0xe8553a, 0.5), core.RGBA(0xe8553a, 0.2)
	t.Dark.Accent, t.Dark.AccentHover, t.Dark.AccentPressed = core.RGB(0xff6b4a), core.RGB(0xff7f62), core.RGB(0xe8553a)
	t.Dark.Focus, t.Dark.Selection = core.RGBA(0xff6b4a, 0.7), core.RGBA(0xff6b4a, 0.24)
	t.Light.SetColor("accentFill", core.RGB(0xe8553a))
	// accent-ink is the accent as text on a light fill of it.
	t.Light.SetColor("accent-ink", core.RGB(0xc8442b))
	t.Light.SetColor("skeleton", core.RGBA(0xe4e4e7, 0.7))
	t.Light.SetColor("chip", core.RGB(0xf4f4f5))
	t.Light.SetColor("well", core.RGB(0xe4e4e7))
	t.Light.SetColor("faint-ink", core.RGB(0xa1a1aa))
	t.Light.SetColor("warn-soft", core.RGB(0xfffbeb))
	t.Light.SetColor("warn-line", core.RGB(0xfde68a))
	t.Light.SetColor("warn-ink", core.RGB(0x92400e))
	t.Light.SetColor("warn-icon", core.RGB(0xd97706))
	t.Light.SetColor("error-soft", core.RGB(0xfff1f2))
	t.Light.SetColor("error-line", core.RGB(0xfecdd3))
	t.Light.SetColor("error-ink", core.RGB(0xbe123c))
	t.Light.SetColor("error-icon", core.RGB(0xf43f5e))
	t.Light.SetColor("ok-icon", core.RGB(0x16a88e))
	t.Dark.SetColor("accentFill", core.RGB(0xff6b4a))
	t.Dark.SetColor("accent-ink", core.RGB(0xff8a6b))
	t.Dark.SetColor("skeleton", core.RGBA(0xffffff, 0.08))
	t.Dark.SetColor("chip", core.RGBA(0xffffff, 0.08))
	t.Dark.SetColor("well", core.RGBA(0xffffff, 0.06))
	t.Dark.SetColor("faint-ink", core.RGB(0x71717a))
	t.Dark.SetColor("warn-soft", core.RGBA(0xf59e0b, 0.12))
	t.Dark.SetColor("warn-line", core.RGBA(0xf59e0b, 0.3))
	t.Dark.SetColor("warn-ink", core.RGB(0xfcd34d))
	t.Dark.SetColor("warn-icon", core.RGB(0xfbbf24))
	t.Dark.SetColor("error-soft", core.RGBA(0xf43f5e, 0.12))
	t.Dark.SetColor("error-line", core.RGBA(0xf43f5e, 0.3))
	t.Dark.SetColor("error-ink", core.RGB(0xfda4af))
	t.Dark.SetColor("error-icon", core.RGB(0xfb7185))
	t.Dark.SetColor("ok-icon", core.RGB(0x3bd6b8))
	return t
}
