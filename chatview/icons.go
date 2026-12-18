package chatview

import (
	"bytes"
	_ "embed"
	"sync"

	"github.com/nsgo-dev/nsgo-agio/agent"
	"github.com/nsgo-dev/nsgo-agio/quota"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"
	ailogo "github.com/yldm-tech/ai-logo/nsgo"
)

// Marks are SVGs drawn in their own brand colors; the monochrome marks of
// pi, xAI and OpenCode use currentColor, which follows the text.
var (
	//go:embed icons/pi.svg
	piSVG []byte
	//go:embed icons/codex.svg
	codexSVG []byte
	//go:embed icons/claude.svg
	claudeSVG []byte
	//go:embed icons/codebuddy.svg
	codeBuddySVG []byte
	//go:embed icons/xai.svg
	xaiSVG []byte
	//go:embed icons/opencode.svg
	openCodeSVG []byte
	//go:embed icons/antigravity.svg
	antigravitySVG []byte
	//go:embed icons/kiro.svg
	kiroSVG []byte
	//go:embed icons/deepseek.svg
	deepseekSVG []byte

	piIcon          = lazySVG(piSVG)
	codexIcon       = lazySVG(codexSVG)
	claudeIcon      = lazySVG(claudeSVG)
	codeBuddyIcon   = lazySVG(codeBuddySVG)
	xaiIcon         = lazySVG(xaiSVG)
	openCodeIcon    = lazySVG(openCodeSVG)
	antigravityIcon = lazySVG(antigravitySVG)
	kiroIcon        = lazySVG(kiroSVG)
	deepseekIcon    = lazySVG(deepseekSVG)

	piMonoIcon       = monoSVG(piSVG)
	xaiMonoIcon      = monoSVG(xaiSVG)
	openCodeMonoIcon = monoSVG(openCodeSVG)
)

// ToolIcon is a tool's mark for sidebar items and menus, where monochrome
// marks stay black or white in dark appearance rather than taking the
// surrounding muted tint.
func ToolIcon(cx *core.Scope, tool agent.Tool) func() *core.SVG {
	dark := cx.Dark
	switch tool {
	case agent.Pi:
		return func() *core.SVG { return piMonoIcon(dark()) }
	case agent.OpenCode:
		return func() *core.SVG { return openCodeMonoIcon(dark()) }
	case agent.Grok:
		return func() *core.SVG { return xaiMonoIcon(dark()) }
	}
	return toolIcon(tool)
}

// DeepSeekIcon is DeepSeek's brand mark.
func DeepSeekIcon() func() *core.SVG { return deepseekIcon }

// everyAPIIcon is EveryAPI's brand mark, from AI Logo.
var everyAPIIcon = ailogo.Func("everyapi", ailogo.Color)

// EveryAPIIcon is EveryAPI's brand mark.
func EveryAPIIcon() func() *core.SVG { return everyAPIIcon }

// toolIcon is a tool's mark, or a generic one for tools without one.
func toolIcon(tool agent.Tool) func() *core.SVG {
	switch tool {
	case agent.Builtin:
		return lucide.Terminal
	case agent.Pi:
		return piIcon
	case agent.Codex:
		return codexIcon
	case agent.Claude:
		return claudeIcon
	case agent.OpenCode:
		return openCodeIcon
	case agent.Grok:
		return xaiIcon
	case agent.Antigravity:
		return antigravityIcon
	case agent.Kiro:
		return kiroIcon
	case agent.CodeBuddy:
		return codeBuddyIcon
	}
	return lucide.Bot
}

// providerIcon is the mark of the company behind a pi provider, or pi's
// own for the providers without one.
func providerIcon(provider string) func() *core.SVG {
	switch provider {
	case "anthropic":
		return claudeIcon
	case "openai", "openai-codex", "azure-openai-responses":
		return codexIcon
	case "xai":
		return xaiIcon
	}
	return piIcon
}

// modelIcon is a model's mark: its provider's under pi, which routes to
// several, else its tool's.
func modelIcon(m agent.Model) func() *core.SVG {
	if m.Tool == agent.Pi && m.Provider != "" {
		return providerIcon(m.Provider)
	}
	// A model an agent reaches through EveryAPI wears its mark.
	if m.Provider == "everyapi" {
		return everyAPIIcon
	}
	return toolIcon(m.Tool)
}

// QuotaIcon is an account's mark for settings and menus, where monochrome
// marks stay black or white in dark appearance.
func QuotaIcon(cx *core.Scope, p quota.Provider) func() *core.SVG {
	if p == quota.Grok || p == quota.PiXAI {
		dark := cx.Dark
		return func() *core.SVG { return xaiMonoIcon(dark()) }
	}
	return quotaIcon(p)
}

// quotaIcon is the mark of an account.
func quotaIcon(p quota.Provider) func() *core.SVG {
	switch p {
	case quota.Claude:
		return claudeIcon
	case quota.Codex, quota.PiCodex:
		return codexIcon
	case quota.Grok, quota.PiXAI:
		return xaiIcon
	case quota.Antigravity:
		return antigravityIcon
	case quota.DeepSeek:
		return deepseekIcon
	case quota.EveryAPI:
		return everyAPIIcon
	}
	return lucide.Wallet
}

// mark draws a mark at size, its currentColor the text's.
func mark(cx *core.Scope, icon func() *core.SVG, size core.Points) core.Node {
	return core.Icon{SVGFunc: icon, Style: core.Style{Width: core.Pt(size), Height: core.Pt(size), FlexShrink: core.NoShrink},
		StyleFunc: ui.Colored(ui.ColorsOf(cx).Text)}
}

// leading is a mark as a chip's or option's leading content.
func leading(icon func() *core.SVG) func(cx *core.Scope, size core.Points) core.Node {
	return func(cx *core.Scope, size core.Points) core.Node { return mark(cx, icon, size-1) }
}

// monoSVG parses monochrome variants of a currentColor SVG: black for
// light appearance and white for dark.
func monoSVG(data []byte) func(dark bool) *core.SVG {
	black := lazySVG(bytes.ReplaceAll(data, []byte("currentColor"), []byte("#000000")))
	white := lazySVG(bytes.ReplaceAll(data, []byte("currentColor"), []byte("#FFFFFF")))
	return func(dark bool) *core.SVG {
		if dark {
			return white()
		}
		return black()
	}
}

// lazySVG parses once on first use, outside package initialization.
func lazySVG(data []byte) func() *core.SVG {
	return sync.OnceValue(func() *core.SVG {
		svg, err := core.ParseSVG(data)
		if err != nil {
			panic(err)
		}
		return svg
	})
}
