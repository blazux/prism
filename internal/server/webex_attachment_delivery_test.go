package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"prism/internal/docker"
	"prism/internal/memory"
	"prism/internal/workspace"
)

func TestWebexAgentReplyDeliversAttachmentsWithExistingPermissions(t *testing.T) {
	for _, mode := range []string{"allowed", "sender-denied", "group-denied", "globally-disabled", "upload-rejected"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			fixture, c, _ := webexFixtureChannel(t)
			ms := fixture.memStore
			if err := ms.SetConfig(t.Context(), webexKey(webexPermToolsKey, c.groupID), "*"); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "sender-denied":
				if err := ms.SetConfig(t.Context(), webexKey(webexPermToolsKey, c.groupID), "other@example.test"); err != nil {
					t.Fatal(err)
				}
			case "group-denied":
				if err := ms.SetGroupToolRestriction(t.Context(), c.groupID, "add_attachment"); err != nil {
					t.Fatal(err)
				}
			case "globally-disabled":
				if err := ms.SetToolPolicy(t.Context(), "add_attachment", "disabled"); err != nil {
					t.Fatal(err)
				}
			}
			if err := ms.SetRoomConfig(t.Context(), memory.RoomConfig{GroupID: c.groupID, AgentModel: "fixture", AgentMaxIter: 4}); err != nil {
				t.Fatal(err)
			}
			const name = "rapport été.txt"
			original := []byte("L’été, déjà prêt — original.\n")
			if err := workspace.WriteFile(fixture.cfg.WorkspaceDir, name, original); err != nil {
				t.Fatal(err)
			}
			var requests atomic.Int32
			var denied atomic.Bool
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					http.NotFound(w, r)
					return
				}
				var body struct {
					Messages []struct {
						Role    string
						Content json.RawMessage
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if requests.Add(1) == 1 {
					args, _ := json.Marshal(map[string]string{"path": name})
					data, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
						"delta":         map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "call-attachment", "type": "function", "function": map[string]string{"name": "add_attachment", "arguments": string(args)}}}},
						"finish_reason": "tool_calls",
					}}})
					fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
					return
				}
				for _, message := range body.Messages {
					if message.Role == "tool" && (strings.Contains(string(message.Content), "permission denied") || strings.Contains(string(message.Content), "disabled") || strings.Contains(string(message.Content), "not available")) {
						denied.Store(true)
					}
				}
				// add_attachment already made its immutable copy before this call.
				if err := workspace.WriteFile(fixture.cfg.WorkspaceDir, name, []byte("changed after attachment")); err != nil {
					t.Error(err)
				}
				text := "Result ready."
				data, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": text}, "finish_reason": "stop"}}})
				fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
			}))
			t.Cleanup(backend.Close)
			s := New(Config{WorkspaceDir: fixture.cfg.WorkspaceDir, PluginDir: t.TempDir(), MultiUser: true, Model: "fixture", LLMBackend: "openai", OpenAIBaseURL: backend.URL})
			s.memStore = ms
			s.docker = docker.WithExecution(nil)
			c.s, c.botID = s, "fixture-bot"
			c.peopleCache = map[string]string{"member": "Member"}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := s.Shutdown(ctx); err != nil {
					t.Error(err)
				}
			})
			var mu sync.Mutex
			var posts []webexFixturePost
			webexTestAPI(t, func(w http.ResponseWriter, r *http.Request) {
				post := readWebexFixturePost(t, r)
				mu.Lock()
				posts = append(posts, post)
				mu.Unlock()
				if post.Name != "" && mode == "upload-rejected" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.WriteHeader(http.StatusCreated)
			})
			c.handleMessage(t.Context(), webexMessage{ID: "message", RoomID: "incoming-space", RoomType: "direct", PersonID: "member", PersonEmail: "member@example.test", Text: "Attach the report"})
			if requests.Load() != 2 {
				t.Fatalf("expected the tool call and final agent response, got %d model calls", requests.Load())
			}
			mu.Lock()
			defer mu.Unlock()
			files, notices := 0, 0
			for _, post := range posts {
				if post.Room != "incoming-space" {
					t.Fatal("direct reply went to the announcement room or another space", post.Room)
				}
				if post.Name != "" {
					files++
					if post.Name != name || !bytes.Equal(post.Data, original) {
						t.Fatal("delivery did not use the immutable add_attachment snapshot")
					}
				}
				if strings.Contains(post.Text, "could not be delivered") {
					notices++
				}
			}
			expectDenied := mode == "sender-denied" || mode == "group-denied" || mode == "globally-disabled"
			if expectDenied {
				if files != 0 || !denied.Load() {
					t.Fatalf("existing tool permissions were bypassed: files=%d denied=%v", files, denied.Load())
				}
			} else if files != 1 {
				t.Fatalf("agent attachment event was lost or sent twice: %d files", files)
			}
			if mode == "upload-rejected" && notices != 1 {
				t.Fatal("failed attachment upload did not notify the sender")
			}
		})
	}
}

func TestWebexScheduledAttachmentsFollowTheirSessionGroup(t *testing.T) {
	s, c, session := webexFixtureChannel(t)
	ms := s.memStore
	other, err := ms.CreateGroup(t.Context(), "Other bot")
	if err != nil {
		t.Fatal(err)
	}
	if err := ms.SetSecret(t.Context(), webexKey(webexTokenSecret, other.ID), "other-bot-token"); err != nil {
		t.Fatal(err)
	}
	if err := ms.SetConfig(t.Context(), webexKey(webexOwnerRoomKey, other.ID), "other-announcement-room"); err != nil {
		t.Fatal(err)
	}
	file := webexFixtureAttachment(t, s, session, "report.txt", []byte("group report"))
	var mu sync.Mutex
	var posts []webexFixturePost
	webexTestAPI(t, func(w http.ResponseWriter, r *http.Request) {
		post := readWebexFixturePost(t, r)
		mu.Lock()
		posts = append(posts, post)
		mu.Unlock()
		fmt.Fprint(w, `{}`)
	})
	if err := s.deliverResponseToChannel(t.Context(), "webex", session, "Scheduled report", responseAttachments{file}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(posts) != 2 || posts[0].Text != "Scheduled report" || posts[1].Name != "report.txt" {
		t.Fatalf("scheduled files missing or duplicated: %+v", posts)
	}
	for _, post := range posts {
		if post.Room != "announcement-room" {
			t.Fatal("scheduled delivery chose another group's configured destination")
		}
	}
	before := len(posts)
	mu.Unlock()
	// An unscoped session must never fall back to another configured bot.
	if err := s.deliverResponseToChannel(t.Context(), "webex", "default", "must not send", responseAttachments{file}); err == nil {
		t.Fatal("unscoped scheduled delivery guessed a group")
	}
	// A real group with no announcement destination also must not fall back.
	if err := ms.SetConfig(t.Context(), webexKey(webexOwnerRoomKey, c.groupID), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.deliverResponseToChannel(t.Context(), "webex", session, "must not send", responseAttachments{file}); err == nil {
		t.Fatal("missing destination silently selected another group's room")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(posts) != before {
		t.Fatal("invalid scheduled targets reached Webex")
	}
}
