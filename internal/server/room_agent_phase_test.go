package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"prism/internal/docker"
)

func TestRoomActivityPhasesDoNotExposeReasoning(t *testing.T) {
	ms := securityStore(t)
	group, err := ms.CreateGroup(t.Context(), "Activity fixture")
	if err != nil {
		t.Fatal(err)
	}
	const privateThought = "Private reasoning that must not leave the agent stream."
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":%q},\"finish_reason\":null}]}\n\n", privateThought)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Visible answer.\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(backend.Close)
	s := New(Config{MultiUser: true, WorkspaceDir: t.TempDir(), PluginDir: t.TempDir(), Model: "fixture", LLMBackend: "openai", OpenAIBaseURL: backend.URL})
	s.memStore = ms
	s.docker = docker.WithExecution(nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	client := &roomClient{groupID: group.ID, send: make(chan []byte, 64)}
	other := &roomClient{groupID: group.ID + 1, send: make(chan []byte, 64)}
	s.rooms.add(client)
	s.rooms.add(other)
	t.Cleanup(func() { s.rooms.remove(client); s.rooms.remove(other) })
	trigger, err := ms.AddRoomMessage(t.Context(), group.ID, nil, "Member", "@agent Answer briefly", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ms.GetRoomConfig(t.Context(), group.ID)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AgentModel = "fixture"
	done := make(chan struct{})
	s.rooms.enqueue(group.ID, func() { defer close(done); s.runRoomAgent(group.ID, cfg, "Member", trigger.Content, trigger.ID) })
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		s.rooms.stop(group.ID)
		t.Fatal("Room fixture did not finish")
	}
	seen := map[string]bool{}
	visible := false
	for len(client.send) > 0 {
		raw := <-client.send
		if strings.Contains(string(raw), privateThought) || strings.Contains(string(raw), "<think>") {
			t.Fatal("private reasoning reached the shared Room")
		}
		var message map[string]any
		if err := json.Unmarshal(raw, &message); err != nil {
			t.Fatal(err)
		}
		if message["type"] == "agent_phase" {
			if len(message) != 3 || message["messageId"] == nil {
				t.Fatalf("phase event contains more than phase metadata: %s", raw)
			}
			phase, _ := message["phase"].(string)
			seen[phase] = true
		}
		if message["type"] == "agent_stream" && message["content"] == "Visible answer." {
			visible = true
		}
	}
	if !seen["thinking"] || !seen["preparing"] || len(seen) != 2 || !visible {
		t.Fatalf("expected private thinking/preparing phases and visible answer: phases=%v visible=%v", seen, visible)
	}
	if len(other.send) != 0 {
		t.Fatal("Room activity escaped its group")
	}
}
