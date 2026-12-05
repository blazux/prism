package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"prism/internal/mcp"
)

func TestMCPRegistrationKeepsConversationScopeAndSettingsRemainGlobal(t *testing.T) {
	store := securityStore(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		json.NewDecoder(r.Body).Decode(&request)
		w.Header().Set("Content-Type", "application/json")
		if request.Method == "notifications/initialized" {
			w.WriteHeader(202)
			return
		}
		result := `{"protocolVersion":"2024-11-05","capabilities":{}}`
		if request.Method == "tools/list" {
			result = `{"tools":[{"name":"fixture_tool","inputSchema":{"type":"object"}}]}`
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, request.ID, result)
	}))
	defer upstream.Close()
	s := &Server{memStore: store, mcpMgr: mcp.NewManager(store)}
	allowed := []string{"desktop-one", "desktop-two"}
	register := func(restriction any, include bool) {
		t.Helper()
		body := map[string]any{"name": "Fixture", "url": upstream.URL}
		if include {
			body["allowedSessions"] = restriction
		}
		encoded, _ := json.Marshal(body)
		w := httptest.NewRecorder()
		s.handleMCPServers(w, httptest.NewRequest("POST", "/api/mcp/servers", strings.NewReader(string(encoded))))
		if w.Code != http.StatusOK {
			t.Fatal(w.Code, w.Body)
		}
	}
	register(allowed, true)
	register(nil, false) // Ordinary reconnect must preserve the restriction.
	for _, session := range []string{"web-workspace", "desktop-one", ""} {
		w := httptest.NewRecorder()
		s.handleMCPServers(w, httptest.NewRequest("GET", "/api/mcp/servers?session="+session, nil))
		var payload struct {
			Servers []mcp.ServerConfig `json:"servers"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &payload) != nil || len(payload.Servers) != 1 || !reflect.DeepEqual(payload.Servers[0].AllowedSessions, allowed) {
			t.Fatal("settings no longer show the same scoped registration", session, w.Code, w.Body)
		}
	}
	if s.mcpMgr.HasTool("global", "fixture_tool", "web-workspace") || !s.mcpMgr.HasTool("global", "fixture_tool", "desktop-one") {
		t.Fatal("POST scope was not applied to the tool catalogue")
	}
	register([]string{}, true)
	register(nil, true) // Explicit null also cannot broaden an existing scope.
	if s.mcpMgr.HasTool("global", "fixture_tool", "desktop-one") {
		t.Fatal("empty allowlist was broadened by a null reconnect")
	}
}
