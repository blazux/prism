package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"prism/internal/agent"
	"prism/internal/docker"
	"prism/internal/memory"
)

type conversationFixture struct {
	server    *Server
	requests  chan string
	url       string
	holdNext  atomic.Bool
	entered   chan struct{}
	cancelled chan struct{}
}

func newConversationFixture(t *testing.T, database bool) *conversationFixture {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
	f := &conversationFixture{requests: make(chan string, 20), entered: make(chan struct{}, 1), cancelled: make(chan struct{})}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if strings.HasSuffix(r.URL.Path, "/models") {
				fmt.Fprint(w, `{"data":[{"id":"fixture"},{"id":"second"}]}`)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		var body json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		f.requests <- string(body)
		w.Header().Set("Content-Type", "text/event-stream")
		if f.holdNext.CompareAndSwap(true, false) {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"A partial response before reset.\"}}]}\n\n")
			w.(http.Flusher).Flush()
			f.entered <- struct{}{}
			<-r.Context().Done()
			close(f.cancelled)
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Synthetic response.\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(model.Close)
	f.server = New(Config{WorkspaceDir: t.TempDir(), PluginDir: t.TempDir(), Model: "fixture", LLMBackend: "openai", OpenAIBaseURL: model.URL, AgentContainer: "fixture"})
	f.server.docker = docker.WithExecution(nil)
	if database {
		f.server.memStore = securityStore(t)
	}
	server := httptest.NewServer(http.HandlerFunc(f.server.handleWS))
	t.Cleanup(server.Close)
	f.url = "ws" + strings.TrimPrefix(server.URL, "http")
	return f
}

func (f *conversationFixture) connect(t *testing.T, session string, forbidden ...string) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.DefaultDialer.Dial(f.url+"?session="+session, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	for {
		var message map[string]any
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if err := c.ReadJSON(&message); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(message)
		for _, marker := range forbidden {
			if strings.Contains(string(raw), marker) {
				t.Fatal("reconnected tab replayed the erased conversation")
			}
		}
		if message["type"] == "run_status" || message["type"] == "run_replay" {
			return c
		}
	}
}

func (f *conversationFixture) turn(t *testing.T, c *websocket.Conn, text string) string {
	t.Helper()
	if err := c.WriteJSON(map[string]any{"type": "chat", "content": text}); err != nil {
		t.Fatal(err)
	}
	var body string
	select {
	case body = <-f.requests:
	case <-time.After(5 * time.Second):
		t.Fatal("model was not called")
	}
	for {
		status := readRunEvent(t, c, "run_status")["status"]
		if status == "completed" {
			return body
		}
		if status != "running" {
			t.Fatalf("turn did not complete: %v", status)
		}
	}
}

func TestModelSwitchKeepsProfileLearningsAndConversation(t *testing.T) {
	f := newConversationFixture(t, false)
	c := f.connect(t, "profile-switch")
	f.server.mu.Lock()
	for client := range f.server.clients {
		client.ag.SetUserProfileFn(func() string { return "SYNTHETIC_PROFILE_MARKER" })
		client.ag.SetLearningsCtxFn(func(context.Context, string) string { return "SYNTHETIC_LEARNING_MARKER" })
	}
	f.server.mu.Unlock()
	first := f.turn(t, c, "FIRST_CONVERSATION_MARKER")
	for _, marker := range []string{"SYNTHETIC_PROFILE_MARKER", "SYNTHETIC_LEARNING_MARKER"} {
		if !strings.Contains(first, marker) {
			t.Fatalf("fixture did not include %s", marker)
		}
	}
	if err := c.WriteJSON(map[string]any{"type": "set_model", "model": "second"}); err != nil {
		t.Fatal(err)
	}
	readRunEvent(t, c, "model_set")
	second := f.turn(t, c, "Second message.")
	for _, marker := range []string{"SYNTHETIC_PROFILE_MARKER", "SYNTHETIC_LEARNING_MARKER", "FIRST_CONVERSATION_MARKER"} {
		if !strings.Contains(second, marker) {
			t.Fatalf("model switch dropped %s", marker)
		}
	}
	var request struct{ Model string }
	if err := json.Unmarshal([]byte(second), &request); err != nil || request.Model != "second" {
		t.Fatalf("wrong model after switch: %q, %v", request.Model, err)
	}
}

func TestConversationResetInvalidatesAllTabsAndKeepsOtherConversations(t *testing.T) {
	for _, database := range []bool{false, true} {
		t.Run(fmt.Sprintf("database=%v", database), func(t *testing.T) {
			f := newConversationFixture(t, database)
			a := f.connect(t, "reset-shared")
			f.turn(t, a, "SYNTHETIC_ERASED_MARKER")
			other := f.connect(t, "reset-other")
			f.turn(t, other, "SYNTHETIC_OTHER_MARKER")
			b := f.connect(t, "reset-shared")
			if err := b.WriteJSON(map[string]any{"type": "reset_chat"}); err != nil {
				t.Fatal(err)
			}
			readRunEvent(t, b, "chat_reset")
			readRunEvent(t, a, "chat_reset")
			f.connect(t, "reset-shared", "SYNTHETIC_ERASED_MARKER")
			// Clearing a peer's stale cache later must not erase a fresh turn
			// already persisted after reset by the requesting tab.
			f.turn(t, b, "SYNTHETIC_AFTER_RESET_MARKER")
			request := f.turn(t, a, "A follow-up from the other tab.")
			if strings.Contains(request, "SYNTHETIC_ERASED_MARKER") {
				t.Fatal("another tab replayed the erased conversation")
			}
			if database && !strings.Contains(request, "SYNTHETIC_AFTER_RESET_MARKER") {
				t.Fatal("refreshing the peer cache lost the fresh post-reset conversation")
			}
			request = f.turn(t, other, "A follow-up in the separate conversation.")
			if !strings.Contains(request, "SYNTHETIC_OTHER_MARKER") {
				t.Fatal("reset changed another conversation")
			}
		})
	}
}

func TestConversationResetFromPeerWaitsForRunningModel(t *testing.T) {
	for _, database := range []bool{false, true} {
		t.Run(fmt.Sprintf("database=%v", database), func(t *testing.T) {
			f := newConversationFixture(t, database)
			a := f.connect(t, "reset-running")
			f.holdNext.Store(true)
			if err := a.WriteJSON(map[string]any{"type": "chat", "content": "SYNTHETIC_ACTIVE_ERASED_MARKER"}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-f.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("model did not start")
			}
			<-f.requests
			b := f.connect(t, "reset-running")
			if err := b.WriteJSON(map[string]any{"type": "reset_chat"}); err != nil {
				t.Fatal(err)
			}
			readRunEvent(t, b, "chat_reset")
			readRunEvent(t, a, "chat_reset")
			select {
			case <-f.cancelled:
			case <-time.After(5 * time.Second):
				t.Fatal("old model request was not cancelled")
			}
			body := f.turn(t, a, "Fresh message after stopping and clearing.")
			if strings.Contains(body, "SYNTHETIC_ACTIVE_ERASED_MARKER") || strings.Contains(body, "A partial response before reset.") {
				t.Fatal("old task restored content after reset")
			}
		})
	}
}

func TestConversationResetWaitsForAgentJobsAndKeepsIndependentWidgetCalls(t *testing.T) {
	s := &Server{}
	c := &Client{sessionID: "reset-job", send: make(chan []byte, 20), ag: agent.New(nil, nil, "fixture", nil, "")}
	agentCtx, finishAgent, err := s.beginAgentJob(t.Context(), c.sessionID)
	if err != nil {
		t.Fatal(err)
	}
	widgetCtx, finishWidget, err := s.beginSessionJob(t.Context(), c.sessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer finishWidget()
	result := make(chan error, 1)
	go func() { result <- s.resetConversation(t.Context(), c) }()
	select {
	case <-agentCtx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("conversation writer was not cancelled")
	}
	if widgetCtx.Err() != nil {
		t.Fatal("clearing conversation cancelled an independent widget tool")
	}
	if _, _, err := s.beginAgentJob(t.Context(), c.sessionID); err == nil {
		t.Fatal("new conversation work started while reset was waiting")
	}
	select {
	case <-result:
		t.Fatal("reset returned before the old writer stopped")
	default:
	}
	finishAgent()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	_, finish, err := s.beginAgentJob(t.Context(), c.sessionID)
	if err != nil {
		t.Fatal("reset left the conversation blocked", err)
	}
	finish()
}

func TestConversationResetDoesNotWaitForSlowTabsOrInvalidateAnotherUser(t *testing.T) {
	c := &Client{sessionID: "u1-board", user: &memory.User{ID: 1}, send: make(chan []byte, 10), ag: agent.New(nil, nil, "fixture", nil, "")}
	slow := &Client{sessionID: c.sessionID, user: c.user, send: make(chan []byte)}
	other := &Client{sessionID: "u2-board", user: &memory.User{ID: 2}, send: make(chan []byte, 10)}
	s := &Server{clients: map[*Client]struct{}{c: {}, slow: {}, other: {}}, completedRuns: map[string]*chatRun{
		runKey(c): {}, runKey(other): {},
	}}
	result := make(chan error, 1)
	go func() { result <- s.resetConversation(t.Context(), c) }()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("clearing conversation waited for a slow tab")
	}
	if !slow.historyReset || other.historyReset || len(other.send) != 0 {
		t.Fatal("reset did not target only the matching conversation")
	}
	if _, exists := s.completedRuns[runKey(c)]; exists {
		t.Fatal("cleared replay was retained")
	}
	if _, exists := s.completedRuns[runKey(other)]; !exists {
		t.Fatal("another user's replay was removed")
	}
}
