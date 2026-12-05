package agent

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"prism/internal/ollama"
)

func desktopScreenshotBatch(names ...string) ollama.Message {
	message := ollama.Message{Role: "assistant"}
	for _, name := range names {
		message.ToolCalls = append(message.ToolCalls, ollama.ToolCall{Function: ollama.ToolCallFunction{
			Name: name, Arguments: json.RawMessage(`{}`),
		}})
	}
	return message
}

func TestDesktopScreenshotsKeepLatestObservationAndOtherImages(t *testing.T) {
	history := []ollama.Message{
		{Role: "user", Content: "Compare with this image", Images: []string{"user-image"}},
		desktopScreenshotBatch("desktop_observe", "inspect_document", "desktop_act"),
		{Role: "tool", Content: "Initial screen", Images: []string{"screen-before"}},
		{Role: "user", Content: "A note injected during the batch"},
		{Role: "tool", Content: "A separate document", Images: []string{"document-image"}},
		{Role: "tool", Content: "Action completed", Images: []string{"screen-after"}},
		desktopScreenshotBatch("desktop_apps"),
		{Role: "tool", Content: "Application launch requested", Images: []string{"screen-launch"}},
		{Role: "assistant", Content: "Application opened"},
		{Role: "tool", Content: "An unassociated image", Images: []string{"unassociated"}},
	}
	original := append([]ollama.Message(nil), history...)
	pruneSupersededDesktopScreenshots(history)
	for i, old := range original {
		got := history[i]
		if i == 2 || i == 5 {
			if len(got.Images) != 0 || got.Content != old.Content+supersededDesktopScreenshot {
				t.Fatalf("superseded screenshot %d was not removed with its result retained: %+v", i, got)
			}
			if len(old.Images) != 1 || old.Images[0] == "" {
				t.Fatal("an in-flight request snapshot was modified")
			}
			got.Images, got.Content = old.Images, old.Content
		}
		if !reflect.DeepEqual(got, old) {
			t.Fatalf("message %d changed unexpectedly: %+v", i, got)
		}
	}
	once, _ := json.Marshal(history)
	pruneSupersededDesktopScreenshots(history)
	twice, _ := json.Marshal(history)
	if string(once) != string(twice) {
		t.Fatal("a second pass duplicated omission markers or removed more images")
	}
}

func TestDesktopScreenshotsNoPixelsDoNotReplaceLastView(t *testing.T) {
	for _, result := range []string{
		"Error: desktop observation and control have not been authorized",
		"Wait completed without screenshot",
		"Installed applications listed",
		"Action completed; screenshot capture failed",
	} {
		t.Run(result, func(t *testing.T) {
			history := []ollama.Message{
				desktopScreenshotBatch("desktop_observe"),
				{Role: "tool", Content: "Current view", Images: []string{"current"}},
				desktopScreenshotBatch("desktop_act"),
				{Role: "tool", Content: result},
			}
			pruneSupersededDesktopScreenshots(history)
			if len(history[1].Images) != 1 || history[1].Content != "Current view" || history[3].Content != result {
				t.Fatalf("metadata-only result removed the available view: %+v", history)
			}
		})
	}
}

func TestDesktopScreenshotsFailureWithPixelsSupersedesAndCrossesTurns(t *testing.T) {
	history := []ollama.Message{
		desktopScreenshotBatch("desktop_observe"),
		{Role: "tool", Content: "First turn", Images: []string{"old"}},
		{Role: "assistant", Content: "Ready"},
		{Role: "user", Content: "Try the button"},
		desktopScreenshotBatch("desktop_act<|channel|>commentary"),
		{Role: "tool", Content: "Error: second action failed; first action completed", Images: []string{"partial"}},
	}
	pruneSupersededDesktopScreenshots(history)
	if len(history[1].Images) != 0 || len(history[5].Images) != 1 || !strings.HasPrefix(history[5].Content, "Error:") {
		t.Fatal("a partial action's new view did not supersede the earlier turn's view")
	}
}
