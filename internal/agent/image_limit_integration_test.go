package agent

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"prism/internal/openai"
	"prism/internal/workspace"
)

// Exercise the real agent, attachment snapshots and OpenAI HTTP adapter together:
// an image limit must change only the outbound view, never rerun completed tools
// or remove images from the conversation and its downloadable attachments.
func TestImageLimitRecoveryPreservesAgentAttachmentsAcrossTurns(t *testing.T) {
	root := t.TempDir()
	pixel := func(value uint8) ([]byte, string) {
		t.Helper()
		var data bytes.Buffer
		canvas := image.NewRGBA(image.Rect(0, 0, 1, 1))
		canvas.Set(0, 0, color.RGBA{R: value, G: 73, B: 191, A: 255})
		if err := png.Encode(&data, canvas); err != nil {
			t.Fatal(err)
		}
		return data.Bytes(), base64.StdEncoding.EncodeToString(data.Bytes())
	}
	var originals [][]byte
	var encoded, paths []string
	for i := 0; i < 11; i++ {
		data, pixels := pixel(uint8(i + 1))
		path := fmt.Sprintf("generated-%02d.png", i+1)
		if err := os.WriteFile(filepath.Join(root, path), data, 0600); err != nil {
			t.Fatal(err)
		}
		originals = append(originals, data)
		encoded, paths = append(encoded, pixels), append(paths, path)
	}
	_, firstUpload := pixel(250)
	_, secondUpload := pixel(251)

	type requestRecord struct {
		images []string
		tools  int
		second bool
	}
	var mu sync.Mutex
	var requests []requestRecord
	var rejected int
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"image-limit-fixture","context_length":500000,"supports_vision":true}]}`)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected provider request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var request struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var record requestRecord
		for _, message := range request.Messages {
			if message.Role == "tool" {
				record.tools++
			}
			if message.Role == "user" && bytes.Contains(message.Content, []byte("second fixture turn")) {
				record.second = true
			}
			var parts []struct {
				Type     string `json:"type"`
				ImageURL struct {
					URL string `json:"url"`
				} `json:"image_url"`
			}
			if json.Unmarshal(message.Content, &parts) != nil {
				continue // ordinary text content
			}
			for _, part := range parts {
				if part.Type != "image_url" {
					continue
				}
				_, pixels, found := strings.Cut(part.ImageURL.URL, ";base64,")
				if !found {
					t.Error("provider received a non-base64 fixture image")
				}
				record.images = append(record.images, pixels)
			}
		}
		mu.Lock()
		requests = append(requests, record)
		if len(record.images) > 8 {
			rejected++
		}
		mu.Unlock()
		if len(record.images) > 8 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"litellm.BadRequestError: OpenAIException - At most 8 image(s) may be provided in one prompt. (parameter=image). Received Model Group=image-limit-fixture","type":null,"param":null,"code":"400"}}`)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		if record.tools < 10 || record.second && record.tools < 11 {
			args, _ := json.Marshal(map[string]string{"path": paths[record.tools]})
			payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
				"delta": map[string]any{"tool_calls": []any{map[string]any{
					"index": 0, "id": fmt.Sprintf("attachment-%d", record.tools+1), "type": "function",
					"function": map[string]any{"name": "add_attachment", "arguments": string(args)},
				}}}, "finish_reason": "tool_calls",
			}}})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", payload)
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Fixture images attached.\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer remote.Close()
	const session = "web-image-limit-fixture"
	executor := &ToolExecutor{workspaceDir: root, sessionID: session}
	a := &Agent{ollama: openai.NewClient(remote.URL+"/v1", "fixture-key"), executor: executor,
		model: "image-limit-fixture", sessionID: session, historyLoaded: true,
		limits: Limits{PromptProfile: "standard", MaxIterations: 20}}
	var attachments []Event
	starts, results := 0, 0
	for _, turn := range []struct{ content, image string }{
		{"first fixture turn: attach the generated files", firstUpload},
		{"second fixture turn: attach one more generated file", secondUpload},
	} {
		events := make(chan Event, 256)
		a.Chat(t.Context(), turn.content, []string{turn.image}, events)
		close(events)
		var response strings.Builder
		for event := range events {
			if event.IsError || event.Type == "error" {
				t.Fatalf("agent failed instead of recovering: %+v", event)
			}
			switch event.Type {
			case "tool_use":
				if event.Tool != "add_attachment" {
					t.Fatalf("unexpected tool %q", event.Tool)
				}
				starts++
			case "tool_result":
				results++
			case "attachment":
				attachments = append(attachments, event)
			case "stream":
				response.WriteString(event.Content)
			}
		}
		if !strings.Contains(response.String(), "Fixture images attached.") {
			t.Fatalf("turn did not complete: %q", response.String())
		}
	}
	if starts != 11 || results != 11 || len(attachments) != 11 {
		t.Fatalf("HTTP retry repeated or lost attachment work: starts=%d results=%d attachments=%d", starts, results, len(attachments))
	}
	seenURLs := make(map[string]bool)
	for i, event := range attachments {
		u, err := url.Parse(event.Path)
		if err != nil {
			t.Fatal(err)
		}
		query := u.Query()
		if u.Path != "/api/chat/attachment" || query.Get("session") != session || query.Get("name") != paths[i] || seenURLs[event.Path] {
			t.Fatalf("attachment %d lost its immutable session-scoped URL: %q", i, event.Path)
		}
		seenURLs[event.Path] = true
		data, err := workspace.ReadFile(root, AttachmentFilePath(session, query.Get("id"), query.Get("name")))
		if err != nil || !bytes.Equal(data, originals[i]) {
			t.Fatalf("attachment %d changed or disappeared: %v", i, err)
		}
		data, err = os.ReadFile(filepath.Join(root, paths[i]))
		if err != nil || !bytes.Equal(data, originals[i]) {
			t.Fatalf("original image %d changed or disappeared: %v", i, err)
		}
	}

	a.histMu.Lock()
	var historyImages []string
	for _, message := range a.history {
		historyImages = append(historyImages, message.Images...)
	}
	a.histMu.Unlock()
	wantHistory := append([]string{firstUpload}, encoded[:10]...)
	wantHistory = append(wantHistory, secondUpload, encoded[10])
	if !reflect.DeepEqual(historyImages, wantHistory) {
		t.Fatalf("provider limit changed original conversation images: got %d want %d", len(historyImages), len(wantHistory))
	}
	mu.Lock()
	gotRequests, gotRejected := append([]requestRecord(nil), requests...), rejected
	mu.Unlock()
	if gotRejected != 1 || len(gotRequests) != 14 {
		t.Fatalf("expected one learned-limit retry across both turns: rejected=%d requests=%d", gotRejected, len(gotRequests))
	}
	for i, request := range gotRequests {
		want := append([]string{firstUpload}, encoded[:request.tools]...)
		if request.second {
			// The second upload precedes the final tool image in history.
			want = append([]string{firstUpload}, encoded[:10]...)
			want = append(want, secondUpload)
			if request.tools == 11 {
				want = append(want, encoded[10])
			}
		}
		if len(want) > 8 && len(request.images) <= 8 {
			want = want[len(want)-8:]
		}
		if !reflect.DeepEqual(request.images, want) {
			t.Fatalf("request %d lost latest-image ordering: got %d images want %d (tools=%d)", i, len(request.images), len(want), request.tools)
		}
	}
}
