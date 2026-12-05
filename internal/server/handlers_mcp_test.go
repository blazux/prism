package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"prism/internal/mcp"
)

func TestMCPConversationScopeCapabilityAndValidation(t *testing.T) {
	s := &Server{mcpMgr: mcp.NewManager(nil)}
	w := httptest.NewRecorder()
	s.handleMCPServers(w, httptest.NewRequest("GET", "/api/mcp/servers", nil))
	var response struct {
		Capabilities struct {
			ConversationScope bool `json:"conversationScope"`
		} `json:"capabilities"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil || !response.Capabilities.ConversationScope {
		t.Fatal("server does not advertise conversation scope", w.Code, w.Body)
	}
	for _, value := range []any{
		[]string{""}, []string{"desktop\nforged"}, []string{strings.Repeat("d", 513)}, make([]string, 4097),
		"desktop", []int{1},
	} {
		body, err := json.Marshal(map[string]any{"name": "fixture", "url": "http://fixture.invalid/mcp", "allowedSessions": value})
		if err != nil {
			t.Fatal(err)
		}
		w = httptest.NewRecorder()
		s.handleMCPServers(w, httptest.NewRequest("POST", "/api/mcp/servers", strings.NewReader(string(body))))
		if w.Code != http.StatusBadRequest {
			t.Fatal("invalid scope was accepted", value, w.Code, w.Body)
		}
	}
}

// Personal MCP servers must be refused outright (403) in MULTI_USER mode —
// group MCP (Admin console) is the only path — and remain fully reachable in
// single-user mode, the exact regression this change must not introduce.
func TestHandleMCPServers_MultiUserRefused(t *testing.T) {
	multi := &Server{cfg: Config{MultiUser: true}, mcpMgr: mcp.NewManager(nil)}
	w := httptest.NewRecorder()
	multi.handleMCPServers(w, httptest.NewRequest("GET", "/api/mcp/servers", nil))
	if w.Code != http.StatusForbidden {
		t.Errorf("multi-user GET /api/mcp/servers: status=%d, want %d", w.Code, http.StatusForbidden)
	}

	single := &Server{cfg: Config{MultiUser: false}, mcpMgr: mcp.NewManager(nil)}
	w = httptest.NewRecorder()
	single.handleMCPServers(w, httptest.NewRequest("GET", "/api/mcp/servers", nil))
	if w.Code == http.StatusForbidden {
		t.Error("single-user mode: personal MCP servers must remain reachable, got 403")
	}
}

func TestHandleMCPServerByID_MultiUserRefused(t *testing.T) {
	multi := &Server{cfg: Config{MultiUser: true}, mcpMgr: mcp.NewManager(nil)}
	w := httptest.NewRecorder()
	multi.handleMCPServerByID(w, httptest.NewRequest("DELETE", "/api/mcp/servers/some-id", nil))
	if w.Code != http.StatusForbidden {
		t.Errorf("multi-user DELETE /api/mcp/servers/<id>: status=%d, want %d", w.Code, http.StatusForbidden)
	}

	single := &Server{cfg: Config{MultiUser: false}, mcpMgr: mcp.NewManager(nil)}
	w = httptest.NewRecorder()
	single.handleMCPServerByID(w, httptest.NewRequest("DELETE", "/api/mcp/servers/some-id", nil))
	if w.Code == http.StatusForbidden {
		t.Error("single-user mode: personal MCP server deletion must remain reachable, got 403")
	}
}
