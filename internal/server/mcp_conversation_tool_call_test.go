package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"prism/internal/mcp"
)

func TestBuiltinHTTPRejectsMCPToolsOutsideTheirConversations(t *testing.T) {
	ms := securityStore(t)
	var calls atomic.Int32
	var denied atomic.Bool
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		result := `{"protocolVersion":"2024-11-05","capabilities":{}}`
		switch request.Method {
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			result = `{"tools":[{"name":"desktop_http_probe","inputSchema":{"type":"object","properties":{}}}]}`
		case "tools/call":
			calls.Add(1)
			result = `{"content":[{"type":"text","text":"fixture desktop action"}]}`
			if denied.Load() {
				result = `{"isError":true,"content":[{"type":"text","text":"Desktop observation and control have not been authorized. Enable Allow desktop observation and control in the tray menu."}]}`
			}
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, request.ID, result)
	}))
	defer peer.Close()
	root := t.TempDir()
	s := New(Config{WorkspaceDir: root, PluginDir: filepath.Join(root, "plugins")})
	s.memStore = ms
	s.mcpMgr = mcp.NewManager(ms)
	if _, err := s.mcpMgr.ConnectForSessions(t.Context(), "global", "Desktop HTTP fixture", peer.URL, "", []string{"desktop-one"}); err != nil {
		t.Fatal(err)
	}
	t.Run("chat broadcasts respect conversation scope", func(t *testing.T) {
		desktop := &Client{sessionID: "desktop-one", send: make(chan []byte, 1)}
		web := &Client{sessionID: "web-workspace", send: make(chan []byte, 1)}
		s.clients[desktop] = struct{}{}
		s.clients[web] = struct{}{}
		defer delete(s.clients, desktop)
		defer delete(s.clients, web)
		s.broadcastMCP("")
		for _, client := range []*Client{desktop, web} {
			select {
			case raw := <-client.send:
				var event struct {
					Type    string             `json:"type"`
					Session string             `json:"session"`
					Servers []mcp.ServerConfig `json:"servers"`
				}
				if err := json.Unmarshal(raw, &event); err != nil {
					t.Fatal(err)
				}
				want := 0
				if client == desktop {
					want = 1
				}
				if event.Type != "mcp_updated" || event.Session != client.sessionID || len(event.Servers) != want {
					t.Fatalf("wrong MCP broadcast for %q: %s", client.sessionID, raw)
				}
			default:
				t.Fatalf("no MCP broadcast for %q", client.sessionID)
			}
		}
	})
	for _, session := range []string{"web-workspace", "desktop-one", "web-workspace"} {
		path := "/api/builtin/desktop_http_probe?session=" + session
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		w := httptest.NewRecorder()
		before := calls.Load()
		s.handleBuiltinTool(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: unexpected HTTP status %d: %s", path, w.Code, w.Body)
		}
		var result struct {
			Result string `json:"result"`
			Error  string `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if session == "desktop-one" {
			if result.Error != "" || result.Result != "fixture desktop action" || calls.Load() != before+1 {
				t.Fatalf("allowed conversation could not invoke MCP via HTTP: %s", w.Body)
			}
		} else if result.Error == "" || result.Result != "" || calls.Load() != before {
			t.Fatalf("unrelated workspace invoked MCP via a guessed HTTP tool name: %s", w.Body)
		}
	}
	t.Run("direct errors retain permission guidance", func(t *testing.T) {
		denied.Store(true)
		defer denied.Store(false)
		w := httptest.NewRecorder()
		s.handleBuiltinTool(w, httptest.NewRequest(http.MethodPost, "/api/builtin/desktop_http_probe?session=desktop-one", strings.NewReader(`{}`)))
		var result struct {
			Error string `json:"error"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || !strings.Contains(result.Error, "Allow desktop observation and control") {
			t.Fatalf("programmatic caller lost the actionable permission message: %s", w.Body)
		}
	})
	// An agent/widget self-call carries a server-bound conversation. Supplying
	// an allowed conversation in the URL cannot borrow that conversation's tools.
	r := httptest.NewRequest(http.MethodPost, "/api/builtin/desktop_http_probe?session=desktop-one", strings.NewReader(`{}`))
	r = r.WithContext(context.WithValue(r.Context(), capabilityScopeKey{}, "web-workspace"))
	w := httptest.NewRecorder()
	before := calls.Load()
	s.handleBuiltinTool(w, r)
	if w.Code != http.StatusForbidden || calls.Load() != before {
		t.Fatalf("bound caller borrowed a desktop conversation: status=%d calls=%d body=%s", w.Code, calls.Load(), w.Body)
	}
}
