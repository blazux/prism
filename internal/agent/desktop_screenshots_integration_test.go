package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"prism/internal/mcp"
	"prism/internal/ollama"
	"prism/internal/workspace"
)

type desktopScreenshotFixtureCall struct {
	name, image string
	failed      bool
}

type desktopScreenshotLimitBackend struct {
	capturingBackend
	steps    [][]desktopScreenshotFixtureCall
	requests []ollama.ChatRequest
}

func (b *desktopScreenshotLimitBackend) Chat(_ context.Context, request ollama.ChatRequest, events chan<- ollama.StreamEvent) {
	// Retain the actual request as it was sent, independently of later live
	// history pruning, just as a remote provider would receive it.
	request.Messages = append([]ollama.Message(nil), request.Messages...)
	images := 0
	for i := range request.Messages {
		request.Messages[i].Images = append([]string(nil), request.Messages[i].Images...)
		images += len(request.Messages[i].Images)
	}
	b.requests = append(b.requests, request)
	if images > 4 {
		events <- ollama.StreamEvent{Err: fmt.Errorf("At most 4 image(s) may be provided in one prompt; received %d", images)}
		return
	}
	step := len(b.requests) - 1
	if step >= len(b.steps) {
		events <- ollama.StreamEvent{Content: "Desktop fixture finished.", Done: true, DoneReason: "stop"}
		return
	}
	var calls []ollama.ToolCall
	for i, call := range b.steps[step] {
		calls = append(calls, ollama.ToolCall{Function: ollama.ToolCallFunction{
			Name: call.name, Arguments: json.RawMessage(fmt.Sprintf(`{"step":%d,"action_index":%d}`, step, i)),
		}})
	}
	events <- ollama.StreamEvent{ToolCalls: calls, Done: true, DoneReason: "tool_calls"}
}

func TestDesktopScreenshotsStayWithinProviderImageLimitAcrossActions(t *testing.T) {
	store := resourceDatabase(t)
	pixel := func(value uint8) string {
		var data bytes.Buffer
		canvas := image.NewRGBA(image.Rect(0, 0, 1, 1))
		canvas.Set(0, 0, color.RGBA{R: value, G: 73, B: 191, A: 255})
		if err := png.Encode(&data, canvas); err != nil {
			t.Fatal(err)
		}
		return base64.StdEncoding.EncodeToString(data.Bytes())
	}
	steps := [][]desktopScreenshotFixtureCall{
		// Both observations occur in one model tool batch: the later state wins.
		{{name: "desktop_observe", image: pixel(1)}, {name: "desktop_act", image: pixel(2)}},
		// A metadata-only listing must not evict the available screenshot.
		{{name: "desktop_apps"}},
		// A partial failure still returns the current state of the interface.
		{{name: "desktop_act", image: pixel(3), failed: true}},
		{{name: "desktop_observe", image: pixel(4)}},
		{{name: "desktop_act", image: pixel(5)}},
		{{name: "desktop_apps", image: pixel(6)}},
		{{name: "desktop_act", image: pixel(7)}},
	}
	var flat []desktopScreenshotFixtureCall
	for _, step := range steps {
		flat = append(flat, step...)
	}
	var calls atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var result any
		switch request.Method {
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "initialize":
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}}
		case "tools/list":
			var tools []mcp.Tool
			for _, name := range []string{"desktop_observe", "desktop_act", "desktop_apps"} {
				tools = append(tools, mcp.Tool{Name: name, Description: "Synthetic desktop fixture.", InputSchema: json.RawMessage(`{"type":"object"}`)})
			}
			result = map[string]any{"tools": tools}
		case "tools/call":
			index := int(calls.Add(1)) - 1
			if index >= len(flat) {
				t.Error("unexpected extra desktop action")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			call := flat[index]
			if request.Params.Name != call.name {
				t.Errorf("action %d: got %q, want %q", index+1, request.Params.Name, call.name)
			}
			content := []map[string]string{{"type": "text", "text": fmt.Sprintf("Desktop fixture result %d.", index+1)}}
			if call.image != "" {
				content = append(content, map[string]string{"type": "image", "data": call.image, "mimeType": "image/png"})
			}
			result = map[string]any{"content": content, "isError": call.failed}
		default:
			t.Errorf("unexpected MCP request %q", request.Method)
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	defer remote.Close()
	const session = "desktop-image-limit"
	manager := mcp.NewManager(store)
	if _, err := manager.ConnectForSessions(t.Context(), PIMScope, "Desktop image fixture", remote.URL, "", []string{session}); err != nil {
		t.Fatal(err)
	}
	backend := &desktopScreenshotLimitBackend{steps: steps}
	executor := &ToolExecutor{workspaceDir: t.TempDir(), sessionID: session}
	executor.SetMCPManager(manager, nil)
	a := &Agent{ollama: backend, executor: executor, model: "four-image-fixture", sessionID: session,
		historyLoaded: true, limits: Limits{PromptProfile: "standard", MaxIterations: len(steps) + 2}}
	userImages := []string{pixel(101), pixel(102), pixel(103)}
	events := make(chan Event, 500)
	a.Chat(t.Context(), "Inspect and operate the synthetic desktop.", userImages, events)
	close(events)
	if len(backend.requests) != len(steps)+1 || int(calls.Load()) != len(flat) {
		t.Fatalf("desktop task stopped early: requests=%d/%d actions=%d/%d", len(backend.requests), len(steps)+1, calls.Load(), len(flat))
	}
	resultsSoFar := 0
	latest := ""
	for index, request := range backend.requests {
		if index > 0 {
			for _, call := range steps[index-1] {
				resultsSoFar++
				if call.image != "" {
					latest = call.image
				}
			}
		}
		var desktopImages []string
		userImageCount := 0
		var resultText strings.Builder
		for _, message := range request.Messages {
			if message.Role == "tool" {
				desktopImages = append(desktopImages, message.Images...)
				resultText.WriteString(message.Content + "\n")
			}
			if message.Role == "user" && len(message.Images) > 0 {
				userImageCount += len(message.Images)
				if !equalImageStrings(message.Images, userImages) {
					t.Errorf("request %d changed the user's reference images", index+1)
				}
			}
		}
		if userImageCount != len(userImages) {
			t.Errorf("request %d retained %d user images, want %d", index+1, userImageCount, len(userImages))
		}
		if latest == "" {
			if len(desktopImages) != 0 {
				t.Errorf("initial request contains desktop pixels")
			}
		} else if len(desktopImages) != 1 || desktopImages[0] != latest {
			t.Errorf("request %d does not contain exactly the latest desktop screenshot (%d images)", index+1, len(desktopImages))
		}
		for result := 1; result <= resultsSoFar; result++ {
			if strings.Count(resultText.String(), fmt.Sprintf("Desktop fixture result %d.", result)) != 1 {
				t.Errorf("request %d lost or duplicated result %d", index+1, result)
			}
		}
	}
	// Context pruning must not remove historical previews from the transcript.
	resultEvents, previews, failures := 0, 0, 0
	seenURLs := map[string]bool{}
	for event := range events {
		if event.Type == "error" {
			t.Errorf("agent failed: %s", event.Content)
		}
		if event.Type != "tool_result" {
			continue
		}
		resultEvents++
		if event.IsError {
			failures++
		}
		if len(event.Images) != 0 {
			t.Error("raw screenshot leaked into the UI event")
		}
		for _, preview := range event.ImageURLs {
			previews++
			if seenURLs[preview] {
				t.Error("historical screenshots share a mutable preview URL")
			}
			seenURLs[preview] = true
			u, err := url.Parse(preview)
			if err != nil {
				t.Fatal(err)
			}
			query := u.Query()
			path := AttachmentFilePath(session, query.Get("id"), query.Get("name"))
			data, err := workspace.ReadFile(executor.workspaceDir, path)
			if err != nil || len(data) == 0 {
				t.Errorf("pruning removed the archived preview: %v", err)
			}
		}
	}
	if resultEvents != len(flat) || previews != 7 || failures != 1 {
		t.Errorf("transcript changed: results=%d previews=%d failures=%d", resultEvents, previews, failures)
	}
}

func equalImageStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
