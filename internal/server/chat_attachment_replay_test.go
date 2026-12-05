package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"prism/internal/agent"
	"prism/internal/ollama"
)

type attachmentReplayBackend struct {
	calls   int
	paths   []string
	waiting chan ollama.ChatRequest
	release chan struct{}
}

func (b *attachmentReplayBackend) Chat(ctx context.Context, req ollama.ChatRequest, out chan<- ollama.StreamEvent) {
	b.calls++
	if b.calls == 1 {
		var calls []ollama.ToolCall
		for _, path := range b.paths {
			args, _ := json.Marshal(map[string]string{"path": path})
			calls = append(calls, ollama.ToolCall{Function: ollama.ToolCallFunction{Name: "add_attachment", Arguments: args}})
		}
		out <- ollama.StreamEvent{ToolCalls: calls, Done: true, DoneReason: "tool_calls"}
		return
	}
	b.waiting <- req
	select {
	case <-b.release:
		out <- ollama.StreamEvent{Content: "Here are the images.", Done: true, DoneReason: "stop"}
	case <-ctx.Done():
	}
}

func (*attachmentReplayBackend) Ping(context.Context) error                   { return nil }
func (*attachmentReplayBackend) ListModels(context.Context) ([]string, error) { return nil, nil }
func (*attachmentReplayBackend) ContextBudgetChars() int                      { return 0 }

func TestResponseAttachmentReplayKeepsURLsAndModelVision(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(fmt.Sprintf("database=%t", durable), func(t *testing.T) {
			root := t.TempDir()
			s := &Server{cfg: Config{WorkspaceDir: root}}
			if durable {
				s.memStore = securityStore(t)
			}
			// Five valid PNGs with trailing bytes represent 20 MiB when their
			// base64 is duplicated in tool_result and attachment events.
			original, _ := base64.StdEncoding.DecodeString(chatTestPNG)
			original = append(original, make([]byte, (3<<19)-len(original))...)
			encoded := base64.StdEncoding.EncodeToString(original)
			backend := &attachmentReplayBackend{waiting: make(chan ollama.ChatRequest, 1), release: make(chan struct{})}
			for i := 0; i < 5; i++ {
				name := fmt.Sprintf("image-%d.png", i)
				if err := os.WriteFile(filepath.Join(root, name), original, 0600); err != nil {
					t.Fatal(err)
				}
				backend.paths = append(backend.paths, name)
			}
			executor := agent.NewToolExecutor(nil, root, t.TempDir(), "", "")
			executor.SetSessionID("image")
			ag := agent.New(backend, executor, "fixture", s.memStore, "")
			ag.SetSession("image", "")
			owner := &Client{sessionID: "image", ag: ag, send: make(chan []byte, 64)}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			run, err := s.beginRun(owner, cancel, "Attach the images", nil)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				defer s.finishRun(run, ctx)
				s.handleChat(ctx, owner, "Attach the images", nil, "")
			}()
			select {
			case req := <-backend.waiting:
				images := 0
				for _, message := range req.Messages {
					if message.Role == "tool" && len(message.Images) == 1 && message.Images[0] == encoded {
						images++
					}
				}
				if images != len(backend.paths) {
					t.Fatalf("model received %d image results, want %d", images, len(backend.paths))
				}
			case <-time.After(5 * time.Second):
				t.Fatal("agent stopped before the model received its image results")
			}

			read := func(c *Client, kind string) map[string]json.RawMessage {
				t.Helper()
				deadline := time.After(5 * time.Second)
				for {
					select {
					case raw := <-c.send:
						var event map[string]json.RawMessage
						if err := json.Unmarshal(raw, &event); err != nil {
							t.Fatal(err)
						}
						if string(event["type"]) == `"`+kind+`"` {
							return event
						}
					case <-deadline:
						t.Fatalf("missing %s event", kind)
					}
				}
			}
			var urls []string
			for range backend.paths {
				event := read(owner, "attachment")
				if len(event["images"]) != 0 {
					t.Fatal("live attachment contains inline image pixels")
				}
				var url string
				_ = json.Unmarshal(event["path"], &url)
				urls = append(urls, url)
			}
			resumed := &Client{sessionID: "image", send: make(chan []byte, 64)}
			s.attachRun(resumed)
			replay := read(resumed, "run_replay")
			var events []agent.Event
			if err := json.Unmarshal(replay["events"], &events); err != nil {
				t.Fatal(err)
			}
			attachments, results := 0, 0
			for _, event := range events {
				if len(event.Images) != 0 {
					t.Fatal("replay contains inline attachment pixels")
				}
				switch event.Type {
				case "attachment":
					if event.Path != urls[attachments] {
						t.Fatal("replay changed an attachment URL")
					}
					attachments++
				case "tool_result":
					results++
				}
			}
			if attachments != len(backend.paths) || results != len(backend.paths) || len(replay["events"]) > 64<<10 || ctx.Err() != nil {
				t.Fatal("attachments or tool results were lost, oversized or cancelled during replay")
			}

			// Download and preview still serve the immutable original after an edit.
			if err := os.WriteFile(filepath.Join(root, backend.paths[0]), []byte("changed"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, suffix := range []string{"", "&preview=1"} {
				w := httptest.NewRecorder()
				s.handleChatAttachment(w, httptest.NewRequest("GET", urls[0]+suffix, nil))
				if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), original) {
					t.Fatal("attachment download/preview lost its original bytes")
				}
			}
			close(backend.release)
			select {
			case <-run.done:
			case <-time.After(5 * time.Second):
				t.Fatal("agent did not complete")
			}
			final := &Client{sessionID: "image", send: make(chan []byte, 64)}
			s.attachRun(final)
			kind := "run_replay"
			if durable {
				kind = "chat_history"
			}
			history := read(final, kind)
			var savedURLs []string
			if durable {
				var messages []struct{ Role, Content string }
				if err := json.Unmarshal(history["messages"], &messages); err != nil {
					t.Fatal(err)
				}
				for _, message := range messages {
					var result struct{ Attachment struct{ URL string } }
					if message.Role == "tool" && json.Unmarshal([]byte(message.Content), &result) == nil && result.Attachment.URL != "" {
						savedURLs = append(savedURLs, result.Attachment.URL)
					}
				}
			} else {
				if err := json.Unmarshal(history["events"], &events); err != nil {
					t.Fatal(err)
				}
				for _, event := range events {
					if event.Type == "attachment" {
						savedURLs = append(savedURLs, event.Path)
					}
				}
			}
			if !slices.Equal(savedURLs, urls) {
				t.Fatal("completed history lost an attachment URL")
			}
			raw, _ := json.Marshal(history)
			if !strings.Contains(string(raw), "Here are the images.") {
				t.Fatal("completed history lost the final response")
			}
		})
	}
}
