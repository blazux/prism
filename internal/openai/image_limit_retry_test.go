package openai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"prism/internal/ollama"
)

type imageLimitWireRequest struct {
	Model         string          `json:"model"`
	StreamOptions map[string]bool `json:"stream_options"`
	Messages      []struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		ToolCallID string          `json:"tool_call_id"`
		ToolCalls  []respToolCall  `json:"tool_calls"`
	} `json:"messages"`
}

func (r imageLimitWireRequest) images() []string {
	var urls []string
	for _, message := range r.Messages {
		var parts []contentPart
		if json.Unmarshal(message.Content, &parts) != nil {
			continue
		}
		for _, part := range parts {
			if part.Type == "image_url" && part.ImageURL != nil {
				urls = append(urls, part.ImageURL.URL)
			}
		}
	}
	return urls
}

func imageLimitReply(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
}

func imageLimitReject(w http.ResponseWriter, limit int) {
	w.WriteHeader(http.StatusBadRequest)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": fmt.Sprintf("litellm.BadRequestError: OpenAIException - At most %d image(s) may be provided in one prompt. (parameter=image). Received Model Group=flash-next", limit)}})
}

func TestChatLearnsImageLimitAcrossClientsWithoutChangingHistory(t *testing.T) {
	var requests []imageLimitWireRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request imageLimitWireRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests = append(requests, request)
		if request.Model == "flash-next" && len(request.images()) > 8 {
			imageLimitReject(w, 8)
			return
		}
		imageLimitReply(w)
	}))
	defer server.Close()
	var images []string
	for i := 1; i <= 10; i++ {
		images = append(images, fmt.Sprintf("fixture-image-%02d", i))
	}
	request := ollama.ChatRequest{Model: "flash-next", Messages: []ollama.Message{
		{Role: "user", Content: "Keep the original photo.", Images: images[:1]},
		{Role: "assistant", ToolCalls: []ollama.ToolCall{toolCall("generate_image"), toolCall("add_attachment")}},
		{Role: "tool", Content: "Generated files remain in /workspace/images/.", Images: images[1:9]},
		{Role: "tool", Content: "Attachment URL remains unchanged.", Images: images[9:]},
	}}
	before, _ := json.Marshal(request)
	for _, model := range []string{"flash-next", "flash-next", "other-model"} {
		request.Model = model
		// The source router constructs a new provider client for each model call.
		client := NewClient(server.URL, "fixture-key")
		events := make(chan ollama.StreamEvent, 10)
		client.Chat(t.Context(), request, events)
		close(events)
		content, _, _, err := drain(events)
		if err != nil || content != "done" {
			t.Fatalf("model=%s content=%q error=%v", model, content, err)
		}
	}
	if len(requests) != 4 {
		t.Fatalf("got %d requests, want one rejection, recovery, cached call and independent model", len(requests))
	}
	var want []string
	for _, image := range images[2:] {
		want = append(want, imageDataURL(image))
	}
	for _, index := range []int{1, 2} {
		if !reflect.DeepEqual(requests[index].images(), want) {
			t.Fatalf("request %d lost the recent images: %v", index, requests[index].images())
		}
		var roles []string
		for _, message := range requests[index].Messages {
			roles = append(roles, message.Role)
		}
		if !reflect.DeepEqual(roles, []string{"user", "assistant", "tool", "tool", "user"}) {
			t.Fatalf("tool batch pairing changed: %v", roles)
		}
		for tool := 0; tool < 2; tool++ {
			if requests[index].Messages[tool+2].ToolCallID != requests[index].Messages[1].ToolCalls[tool].ID {
				t.Fatal("an image retry split or changed tool result IDs")
			}
		}
	}
	if len(requests[0].images()) != 10 || len(requests[3].images()) != 10 {
		t.Fatal("a limit was guessed or leaked into another model")
	}
	request.Model = "flash-next"
	after, _ := json.Marshal(request)
	if string(before) != string(after) {
		t.Fatal("outbound image filtering mutated conversation history")
	}
}

func TestChatImageLimitRetryIsBoundedAndSpecific(t *testing.T) {
	for _, scenario := range []struct {
		name, body string
		wantCalls  int
	}{
		{"valid image limit", `{"error":{"message":"At most 1 image(s) may be provided in one prompt."}}`, 2},
		{"unrelated error", `{"error":{"message":"Invalid temperature."}}`, 1},
		{"text only", `{"error":{"message":"At most 0 image(s) may be provided in one prompt."}}`, 1},
		{"already below limit", `{"error":{"message":"At most 8 image(s) may be provided in one prompt."}}`, 1},
		{"unstructured text", `At most 1 image(s) may be provided in one prompt.`, 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, scenario.body)
			}))
			defer server.Close()
			events := make(chan ollama.StreamEvent, 10)
			NewClient(server.URL, "").Chat(t.Context(), ollama.ChatRequest{Model: "fixture", Messages: []ollama.Message{{Role: "user", Images: []string{"one", "two"}}}}, events)
			close(events)
			_, _, _, err := drain(events)
			if err == nil || !strings.Contains(err.Error(), scenario.body) || calls != scenario.wantCalls {
				t.Fatalf("calls=%d, want=%d, error=%v", calls, scenario.wantCalls, err)
			}
		})
	}
}

func TestChatImageLimitAndStreamOptionsFallbacksInEitherOrder(t *testing.T) {
	for _, imageFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("image-first=%v", imageFirst), func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				var request imageLimitWireRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if len(request.images()) > 1 && (imageFirst || request.StreamOptions == nil) {
					imageLimitReject(w, 1)
				} else if request.StreamOptions != nil {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"error":{"message":"stream_options is unsupported"}}`)
				} else {
					imageLimitReply(w)
				}
			}))
			defer server.Close()
			events := make(chan ollama.StreamEvent, 10)
			NewClient(server.URL, "").Chat(t.Context(), ollama.ChatRequest{Model: "fixture", Messages: []ollama.Message{{Role: "user", Images: []string{"one", "two"}}}}, events)
			close(events)
			content, _, _, err := drain(events)
			if err != nil || content != "done" || calls != 3 {
				t.Fatalf("calls=%d content=%q error=%v", calls, content, err)
			}
		})
	}
}
