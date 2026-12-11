package chatview

import (
	"testing"

	"github.com/oneo-me/nsgo-agio/agent"
)

func TestOffMarksAreGrey(t *testing.T) {
	for _, data := range [][]byte{piSVG, codexSVG, claudeSVG, codeBuddySVG, xaiSVG, openCodeSVG, antigravitySVG, kiroSVG, deepseekSVG, []byte(terminalSVG)} {
		grey := markColor.ReplaceAll(data, []byte(offGrey))
		for _, c := range markColor.FindAll(grey, -1) {
			if string(c) != offGrey {
				t.Fatalf("a color is left: %s", c)
			}
		}
	}
	for _, tool := range append(agent.Tools, agent.Builtin, "unknown") {
		if ToolIconOff(tool)() == nil {
			t.Fatalf("%s has no grey mark", tool)
		}
	}
	if DeepSeekIconOff()() == nil || EveryAPIIconOff()() == nil || ServiceIconOff()() == nil {
		t.Fatal("a service has no grey mark")
	}
}
