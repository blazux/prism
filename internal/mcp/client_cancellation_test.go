package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCancelledToolCallClosesTransportAndDoesNotPoisonNextCall(t *testing.T) {
	started, stopped, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     int64 `json:"id"`
			Params struct {
				Arguments struct {
					Holding bool `json:"holding"`
				} `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		if request.Params.Arguments.Holding {
			close(started)
			select {
			case <-r.Context().Done():
				close(stopped)
			case <-release:
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID,
			"result": map[string]any{"content": []map[string]string{{"type": "text", "text": "next request succeeded"}}}})
	}))
	defer func() {
		close(release)
		server.Close()
	}()
	client := NewClient(server.URL, "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := client.CallToolResult(ctx, "fixture", json.RawMessage(`{"holding":true}`))
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("Tool request did not reach the server")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled call error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Tool call did not stop")
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Cancellation did not close the request transport")
	}
	next, err := client.CallTool(t.Context(), "fixture", json.RawMessage(`{}`))
	if err != nil || next != "next request succeeded" {
		t.Fatalf("Next call failed after cancellation: %q, %v", next, err)
	}
}
