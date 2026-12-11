package chatview

import (
	"regexp"
	"sync"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/oneo-me/nsgo-agio/agent"
	ailogo "github.com/yldm-tech/ai-logo/nsgo"
)

// Lucide's terminal, bot and cloud (ISC), the generic marks, as sources a
// grey copy is made from.
const (
	terminalSVG = `<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 19h8"/><path d="m4 17 6-6-6-6"/></svg>`
	botSVG      = `<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 8V4H8"/><rect width="16" height="12" x="4" y="8" rx="2"/><path d="M2 14h2"/><path d="M20 14h2"/><path d="M15 13v2"/><path d="M9 13v2"/></svg>`
	cloudSVG    = `<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M17.5 19H9a7 7 0 1 1 6.71-9h1.79a4.5 4.5 0 1 1 0 9Z"/></svg>`
)

// markColor matches the colors a mark is painted with.
var markColor = regexp.MustCompile(`#[0-9A-Fa-f]{3,8}\b|currentColor|rgba?\([^)]*\)|\b(?:white|black)\b`)

// offGrey is a system grey that reads as off in light and dark appearance.
const offGrey = "#8E8E93"

var offIcons sync.Map

// offIcon is a mark painted all in grey, standing for something turned off. NSGo's settings cannot dim a sidebar row yet (https://github.com/nsgo-dev/nsgo/issues/4179), and the sidebar draws colored marks as they are, so the grey is in the mark itself.
func offIcon(name string, data func() []byte) func() *core.SVG {
	return func() *core.SVG {
		if svg, ok := offIcons.Load(name); ok {
			return svg.(*core.SVG)
		}
		svg, err := core.ParseSVG(markColor.ReplaceAll(data(), []byte(offGrey)))
		if err != nil {
			panic(err)
		}
		actual, _ := offIcons.LoadOrStore(name, svg)
		return actual.(*core.SVG)
	}
}

// ToolIconOff is a tool's mark in grey, for a tool whose models are all
// turned off.
func ToolIconOff(tool agent.Tool) func() *core.SVG {
	data := map[agent.Tool][]byte{agent.Builtin: []byte(terminalSVG), agent.Pi: piSVG, agent.Codex: codexSVG, agent.Claude: claudeSVG,
		agent.OpenCode: openCodeSVG, agent.Grok: xaiSVG, agent.Antigravity: antigravitySVG, agent.Kiro: kiroSVG, agent.CodeBuddy: codeBuddySVG}[tool]
	if data == nil {
		return offIcon("bot", func() []byte { return []byte(botSVG) })
	}
	return offIcon(string(tool), func() []byte { return data })
}

// DeepSeekIconOff, EveryAPIIconOff and ServiceIconOff are the marks of
// model services in grey.
func DeepSeekIconOff() func() *core.SVG {
	return offIcon("deepseek", func() []byte { return deepseekSVG })
}

func EveryAPIIconOff() func() *core.SVG {
	return offIcon("everyapi", func() []byte {
		data, err := ailogo.Read("everyapi", ailogo.Color)
		if err != nil {
			panic(err)
		}
		return data
	})
}

func ServiceIconOff() func() *core.SVG {
	return offIcon("cloud", func() []byte { return []byte(cloudSVG) })
}
