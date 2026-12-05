package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"prism/internal/mcp"
)

func TestMCPConversationScopeControlsCatalogueIntrospectionAndExecution(t *testing.T) {
	ms := resourceDatabase(t)
	ctx := t.Context()
	var desktopCalls, ordinaryCalls atomic.Int32
	remote := func(name string, calls *atomic.Int32) *httptest.Server {
		t.Helper()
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
				result = fmt.Sprintf(`{"tools":[{"name":%q,"inputSchema":{"type":"object","properties":{}}}]}`, name)
			case "tools/call":
				calls.Add(1)
				result = fmt.Sprintf(`{"content":[{"type":"text","text":%q}]}`, name+" executed")
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, request.ID, result)
		}))
		t.Cleanup(peer.Close)
		return peer
	}
	manager := mcp.NewManager(ms)
	desktop := remote("desktop_scope_probe", &desktopCalls)
	ordinary := remote("ordinary_scope_probe", &ordinaryCalls)
	if _, err := manager.ConnectForSessions(ctx, PIMScope, "Desktop fixture", desktop.URL, "", []string{"desktop-one", "desktop-two"}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Connect(ctx, PIMScope, "Ordinary fixture", ordinary.URL, ""); err != nil {
		t.Fatal(err)
	}
	// Recreate the manager so access must be recovered from persisted settings,
	// rather than retained only by the process which registered the connector.
	manager = mcp.NewManager(ms)
	for _, session := range []string{"desktop-one", "web-workspace", "desktop-two", "", "web-workspace"} {
		t.Run(session, func(t *testing.T) {
			executor := &ToolExecutor{sessionID: session}
			executor.SetMCPManager(manager, nil)
			allowed := session == "desktop-one" || session == "desktop-two"
			want := []string{"ordinary_scope_probe"}
			if allowed {
				want = []string{"desktop_scope_probe", "ordinary_scope_probe"}
			}
			var names []string
			for _, tool := range executor.AllDynamicTools() {
				names = append(names, tool.Function.Name)
			}
			if !reflect.DeepEqual(names, want) {
				t.Fatalf("session %q catalogue = %v, want %v", session, names, want)
			}
			servers, err := executor.MCPServers(ctx)
			if err != nil || len(servers) != len(want) {
				t.Fatalf("session %q introspection exposed the wrong servers: %#v, %v", session, servers, err)
			}
			before := desktopCalls.Load()
			out, images, err := executor.Execute(ctx, "desktop_scope_probe", json.RawMessage(`{}`))
			if allowed {
				if err != nil || out != "desktop_scope_probe executed" || desktopCalls.Load() != before+1 {
					t.Fatalf("authorized conversation could not invoke desktop tool: %q, %v", out, err)
				}
			} else if err == nil || out != "" || len(images) != 0 || desktopCalls.Load() != before {
				t.Fatalf("unrelated conversation invoked or received desktop output: %q, %v", out, err)
			}
			out, _, err = executor.Execute(ctx, "ordinary_scope_probe", json.RawMessage(`{}`))
			if err != nil || out != "ordinary_scope_probe executed" {
				t.Fatalf("ordinary installation MCP was restricted: %q, %v", out, err)
			}
		})
	}
	if desktopCalls.Load() != 2 || ordinaryCalls.Load() != 5 {
		t.Fatalf("unexpected upstream calls: desktop=%d ordinary=%d", desktopCalls.Load(), ordinaryCalls.Load())
	}
}
