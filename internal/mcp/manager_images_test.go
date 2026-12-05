package mcp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestMCPMultimodalRoutingKeepsConversationACLAndRecoversStaleSessions(t *testing.T) {
	store := refreshStore(t)
	encoded, _ := fixturePNG(t)
	var initialized, calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			initialized.Add(1)
			w.Header().Set("Mcp-Session-Id", "current-session")
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}}
		case "tools/list":
			result = map[string]any{"tools": []Tool{{Name: "capture", InputSchema: json.RawMessage(`{"type":"object"}`)}}}
		case "tools/call":
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			result = imageResponse(t, encoded, false)
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	defer server.Close()
	manager := NewManager(store)
	if _, err := manager.ConnectForSessions(t.Context(), "global", "Private capture", server.URL, "", []string{"desktop"}); err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{"", "web", "telegram"} {
		result, err := manager.CallToolResult(t.Context(), "global", "capture", json.RawMessage(`{"session":"desktop"}`), session)
		if !errors.Is(err, ErrConversationDenied) || result.Text != "" || len(result.Images) != 0 || calls.Load() != 0 {
			t.Fatal("unauthorized multimodal invocation reached the server", session, result, err)
		}
	}
	result, err := manager.CallToolResult(t.Context(), "global", "capture", nil, "desktop")
	if err != nil || len(result.Images) != 1 || result.Images[0] != encoded || result.Text != "Desktop state before and after." {
		t.Fatal("image result lost during session recovery", result.Text, len(result.Images), err)
	}
	if initialized.Load() != 2 || calls.Load() != 2 {
		t.Fatal("stale session was not reinitialized exactly once", initialized.Load(), calls.Load())
	}
	text, err := manager.CallTool(t.Context(), "global", "capture", nil, "desktop")
	if err != nil || text != result.Text {
		t.Fatal("legacy manager text API changed", text, err)
	}
}
