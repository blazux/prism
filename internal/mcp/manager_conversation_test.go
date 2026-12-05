package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
)

func conversationServer(t *testing.T, toolName, label string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	calls := new(atomic.Int32)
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
			w.WriteHeader(202)
			return
		case "initialize":
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}}
		case "tools/list":
			result = map[string]any{"tools": []Tool{{Name: toolName, Description: label, InputSchema: json.RawMessage(`{"type":"object"}`)}}}
		case "tools/call":
			calls.Add(1)
			result = map[string]any{"content": []map[string]string{{"type": "text", "text": label}}}
		default:
			t.Errorf("unexpected MCP request: %s", request.Method)
			w.WriteHeader(400)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	t.Cleanup(server.Close)
	return server, calls
}

func TestConversationRestrictionPersistsAcrossReloadReconnectRefreshAndEnable(t *testing.T) {
	store := refreshStore(t)
	manager := NewManager(store)
	ctx := t.Context()
	upstream, calls := conversationServer(t, "scoped_tool", "scoped")
	allowed := []string{"desktop-one", "desktop-two"}
	if _, err := manager.ConnectForSessions(ctx, "global", "Scoped", upstream.URL, "", allowed); err != nil {
		t.Fatal(err)
	}
	ordinary, ordinaryCalls := conversationServer(t, "normal_tool", "normal")
	if _, err := manager.Connect(ctx, "global", "Ordinary", ordinary.URL, ""); err != nil {
		t.Fatal(err)
	}
	// An omitted restriction on an ordinary reconnect must never broaden the
	// access which was explicitly attached to a previous registration.
	if _, err := manager.Connect(ctx, "global", "Scoped", upstream.URL, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Refresh(ctx, "global", "scoped"); err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{false, true} {
		if err := manager.SetEnabled(ctx, "global", "scoped", enabled); err != nil {
			t.Fatal(err)
		}
	}
	manager = NewManager(store) // No process-local allowlist may be required.
	rows, err := manager.List(ctx, "global")
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	for _, row := range rows {
		if row.ID == "scoped" && !reflect.DeepEqual(row.AllowedSessions, allowed) {
			t.Fatal("restriction lost across lifecycle operations", row)
		}
	}
	for _, conversation := range []string{"web-workspace", "", "telegram"} {
		visible, err := manager.ListForSession(ctx, "global", conversation)
		if err != nil || len(visible) != 1 || visible[0].ID != "ordinary" {
			t.Fatal("connection leaked to another conversation", conversation, visible, err)
		}
		catalog := manager.ToOllamaTools("global", conversation)
		if len(catalog) != 1 || catalog[0].Function.Name != "normal_tool" || manager.HasTool("global", "scoped_tool", conversation) {
			t.Fatal("restricted schema exposed", conversation, catalog)
		}
		// Guessing the name, or putting an allowed conversation in untrusted tool
		// arguments, cannot bypass the server-resolved invocation context.
		if _, err := manager.CallTool(ctx, "global", "scoped_tool", json.RawMessage(`{"session":"desktop-one"}`), conversation); !errors.Is(err, ErrConversationDenied) {
			t.Fatal("restricted direct call was not denied", conversation, err)
		}
		if out, err := manager.CallTool(ctx, "global", "normal_tool", nil, conversation); err != nil || out != "normal" {
			t.Fatal("ordinary MCP changed", conversation, out, err)
		}
	}
	if calls.Load() != 0 || ordinaryCalls.Load() != 3 {
		t.Fatal("denied call reached upstream", calls.Load(), ordinaryCalls.Load())
	}
	for _, conversation := range allowed {
		if tools := manager.ToOllamaTools("global", conversation); len(tools) != 2 || !manager.HasTool("global", "scoped_tool", conversation) {
			t.Fatal("allowed conversation lost its tools", conversation, tools)
		}
		if out, err := manager.CallTool(ctx, "global", "scoped_tool", nil, conversation); err != nil || out != "scoped" {
			t.Fatal(conversation, out, err)
		}
	}
	if calls.Load() != 2 {
		t.Fatal("allowed call did not reach upstream", calls.Load())
	}
	if _, err := manager.ConnectForSessions(ctx, "global", "Scoped", upstream.URL, "", []string{}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Connect(ctx, "global", "Scoped", upstream.URL, ""); err != nil {
		t.Fatal(err)
	}
	for _, conversation := range append(allowed, "") {
		if manager.HasTool("global", "scoped_tool", conversation) {
			t.Fatal("empty restriction was treated as unrestricted", conversation)
		}
		if _, err := manager.CallTool(ctx, "global", "scoped_tool", nil, conversation); !errors.Is(err, ErrConversationDenied) {
			t.Fatal(err)
		}
	}
	rows, _ = manager.List(ctx, "global")
	for _, row := range rows {
		if row.ID == "scoped" && (row.AllowedSessions == nil || len(row.AllowedSessions) != 0) {
			t.Fatal("empty restriction not persisted", row)
		}
	}
}

func TestConversationFilteringPrecedesDuplicateToolResolution(t *testing.T) {
	manager := NewManager(refreshStore(t))
	ctx := t.Context()
	scoped, scopedCalls := conversationServer(t, "duplicate", "restricted")
	ordinary, ordinaryCalls := conversationServer(t, "duplicate", "ordinary")
	if _, err := manager.ConnectForSessions(ctx, "global", "A Scoped", scoped.URL, "", []string{"desktop"}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Connect(ctx, "global", "B Ordinary", ordinary.URL, ""); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ conversation, want string }{{"desktop", "restricted"}, {"web", "ordinary"}, {"", "ordinary"}} {
		catalog := manager.ToOllamaTools("global", test.conversation)
		if len(catalog) != 1 || catalog[0].Function.Description != test.want {
			t.Fatal("filtered catalog selected the wrong duplicate", test, catalog)
		}
		out, err := manager.CallTool(ctx, "global", "duplicate", nil, test.conversation)
		if err != nil || out != test.want {
			t.Fatal("dispatch differs from filtered schema", test, out, err)
		}
	}
	if scopedCalls.Load() != 1 || ordinaryCalls.Load() != 2 {
		t.Fatal(fmt.Sprintf("wrong upstream counts: %d / %d", scopedCalls.Load(), ordinaryCalls.Load()))
	}
}

func TestOAuthCompletionPreservesConversationRestriction(t *testing.T) {
	for _, allowed := range [][]string{{"desktop"}, {}} {
		t.Run(fmt.Sprint(allowed), func(t *testing.T) {
			manager := NewManager(refreshStore(t))
			var origin string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/.well-known/oauth-protected-resource":
					json.NewEncoder(w).Encode(map[string]any{"resource": origin + "/mcp", "authorization_servers": []string{origin}})
				case "/.well-known/oauth-authorization-server":
					json.NewEncoder(w).Encode(map[string]any{"authorization_endpoint": origin + "/authorize", "token_endpoint": origin + "/token", "registration_endpoint": origin + "/register"})
				case "/register":
					fmt.Fprint(w, `{"client_id":"fixture-client"}`)
				case "/token":
					fmt.Fprint(w, `{"access_token":"fixture-token","token_type":"Bearer","expires_in":3600}`)
				case "/mcp":
					if r.Header.Get("Authorization") != "Bearer fixture-token" {
						w.WriteHeader(401)
						return
					}
					var request struct {
						ID     json.RawMessage `json:"id"`
						Method string          `json:"method"`
					}
					json.NewDecoder(r.Body).Decode(&request)
					if request.Method == "notifications/initialized" {
						w.WriteHeader(202)
						return
					}
					result := `{"protocolVersion":"2024-11-05","capabilities":{}}`
					if request.Method == "tools/list" {
						result = `{"tools":[{"name":"fixture_tool","inputSchema":{"type":"object"}}]}`
					}
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, request.ID, result)
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()
			origin = upstream.URL
			_, state, err := manager.StartOAuthForSessions(t.Context(), "global", "Scoped OAuth", origin+"/mcp", "", "http://callback.test/", allowed)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := manager.CompleteOAuth(t.Context(), state, "fixture-code"); err != nil {
				t.Fatal(err)
			}
			rows, err := manager.List(t.Context(), "global")
			if err != nil || len(rows) != 1 || !reflect.DeepEqual(rows[0].AllowedSessions, allowed) {
				t.Fatal("OAuth completion broadened the restricted connection", rows, err)
			}
			if manager.HasTool("global", "fixture_tool", "web") || manager.HasTool("global", "fixture_tool", "desktop") != (len(allowed) != 0) {
				t.Fatal("OAuth scope was not enforced")
			}
		})
	}
}
