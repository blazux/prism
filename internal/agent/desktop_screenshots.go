package agent

import (
	"strings"

	"prism/internal/ollama"
)

const supersededDesktopScreenshot = "\n[Earlier desktop screenshot omitted: a newer desktop observation follows. The action result is retained.]"

// pruneSupersededDesktopScreenshots keeps the latest desktop view in the live
// model context. Screens are transient observations, unlike user attachments or
// images returned by other tools. Tool results have no name of their own, so use
// their position in the preceding assistant batch, as the provider adapters do.
// Text, tool-call ordering and archived preview URLs remain unchanged.
// The caller must hold histMu. Assigning Images (rather than changing its elements)
// leaves shallow message snapshots used by an in-flight request intact.
func pruneSupersededDesktopScreenshots(history []ollama.Message) {
	var calls []ollama.ToolCall
	next, latest := 0, -1
	for i := range history {
		message := &history[i]
		if message.Role == "assistant" {
			calls, next = message.ToolCalls, 0
			continue
		}
		if message.Role != "tool" || next >= len(calls) {
			continue
		}
		name := calls[next].Function.Name
		next++
		// Match the execution loop's handling of leaked model template markers.
		if index := strings.Index(name, "<|"); index >= 0 {
			name = strings.TrimSpace(name[:index])
		}
		if name != "desktop_observe" && name != "desktop_act" && name != "desktop_apps" {
			continue
		}
		if len(message.Images) == 0 {
			continue // a failed or metadata-only observation cannot replace pixels
		}
		if latest >= 0 {
			history[latest].Images = nil
			history[latest].Content += supersededDesktopScreenshot
		}
		latest = i
	}
}
