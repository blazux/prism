package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"prism/internal/mcp"
	"prism/internal/ollama"
)

type mcpVisionBackend struct {
	capturingBackend
	calls   int
	results []ollama.Message
}

func (b *mcpVisionBackend) Chat(_ context.Context, request ollama.ChatRequest, events chan<- ollama.StreamEvent) {
	b.calls++
	if b.calls == 1 {
		events <- ollama.StreamEvent{ToolCalls: []ollama.ToolCall{{Function: ollama.ToolCallFunction{
			Name: "inspect_fixture", Arguments: json.RawMessage(`{}`),
		}}}, Done: true, DoneReason: "tool_calls"}
		return
	}
	for _, message := range request.Messages {
		if message.Role == "tool" {
			b.results = append(b.results, message)
		}
	}
	events <- ollama.StreamEvent{Content: "Inspection finished.", Done: true, DoneReason: "stop"}
}

func TestMCPImagesReachTheNextModelCallWithoutAnAttachmentTool(t *testing.T) {
	store := resourceDatabase(t)
	var pixels bytes.Buffer
	canvas := image.NewRGBA(image.Rect(0, 0, 1, 1))
	canvas.Set(0, 0, color.RGBA{R: 71, G: 133, B: 219, A: 255})
	if err := png.Encode(&pixels, canvas); err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(pixels.Bytes())
	var failed atomic.Bool
	var remoteCalls atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(400)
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
			result = map[string]any{"tools": []mcp.Tool{{Name: "inspect_fixture", Description: "Return the current state.", InputSchema: json.RawMessage(`{"type":"object"}`)}}}
		case "tools/call":
			remoteCalls.Add(1)
			result = map[string]any{"isError": failed.Load(), "content": []map[string]string{
				{"type": "text", "text": "The resulting state is shown in this image."},
				{"type": "image", "data": encoded, "mimeType": "image/png"},
			}}
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	defer remote.Close()
	manager := mcp.NewManager(store)
	if _, err := manager.ConnectForSessions(t.Context(), PIMScope, "Visual fixture", remote.URL, "", []string{"desktop-vision"}); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name, session string
		blind, failed bool
	}{
		{name: "vision", session: "desktop-vision"},
		{name: "partial action failure", session: "desktop-vision", failed: true},
		{name: "configured without vision", session: "desktop-vision", blind: true},
		{name: "unrelated conversation", session: "web-workspace"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			failed.Store(scenario.failed)
			before := remoteCalls.Load()
			backend := &mcpVisionBackend{}
			executor := &ToolExecutor{workspaceDir: t.TempDir(), sessionID: scenario.session, chatBlind: scenario.blind}
			executor.SetMCPManager(manager, nil)
			a := &Agent{ollama: backend, executor: executor, model: "fixture", sessionID: scenario.session,
				chatBlind: scenario.blind, historyLoaded: true, limits: Limits{PromptProfile: "standard", MaxIterations: 3}}
			events := make(chan Event, 100)
			a.Chat(t.Context(), "Inspect the current application.", nil, events)
			close(events)
			if backend.calls != 2 || len(backend.results) != 1 {
				t.Fatalf("expected one tool then the next model call, calls=%d results=%d", backend.calls, len(backend.results))
			}
			message := backend.results[0]
			allowed := scenario.session == "desktop-vision"
			if allowed {
				if remoteCalls.Load() != before+1 || !strings.Contains(message.Content, "The resulting state") {
					t.Fatal("authorized MCP call was not executed", remoteCalls.Load(), message.Content)
				}
				if !scenario.blind && (len(message.Images) != 1 || message.Images[0] != encoded) {
					t.Fatalf("MCP pixels were not delivered directly to the next model call: %d images", len(message.Images))
				}
				if scenario.blind && (len(message.Images) != 0 || !strings.Contains(message.Content, "configured without vision")) {
					t.Fatal("text-only model received pixels or no explanation", message.Content)
				}
				if scenario.failed && strings.Count(message.Content, "The resulting state") != 1 {
					t.Fatal("partial action failure duplicated its tool output in the model context", message.Content)
				}
			} else if remoteCalls.Load() != before || len(message.Images) != 0 {
				t.Fatal("unrelated conversation received desktop pixels")
			}
			toolResults := 0
			for event := range events {
				if event.Type == "tool_start" && event.Tool == "add_attachment" {
					t.Fatal("MCP vision still requires an attachment-tool roundtrip")
				}
				if event.Type != "tool_result" {
					continue
				}
				toolResults++
				if event.IsError != (!allowed || scenario.failed) {
					t.Fatal("partial action failure or denial was hidden", event.IsError)
				}
				if len(event.Images) != 0 || allowed && len(event.ImageURLs) != 1 {
					t.Fatal("UI replay duplicated binary images or lost its preview URLs")
				}
				payload, err := json.Marshal(event)
				if err != nil || bytes.Contains(payload, []byte(encoded)) {
					t.Fatal("image base64 leaked into the browser replay event", err)
				}
			}
			if toolResults != 1 {
				t.Fatal("unexpected tool-result event count", toolResults)
			}
		})
	}
}
