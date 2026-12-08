package openai

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func imageParts(text string, urls ...string) []contentPart {
	parts := []contentPart{{Type: "text", Text: text}}
	for _, url := range urls {
		parts = append(parts, contentPart{Type: "image_url", ImageURL: &imageURLField{URL: url}})
	}
	return parts
}

func projectedImageURLs(messages []chatMsg) []string {
	var urls []string
	for _, message := range messages {
		if parts, ok := message.Content.([]contentPart); ok {
			for _, part := range parts {
				if part.Type == "image_url" && part.ImageURL != nil {
					urls = append(urls, part.ImageURL.URL)
				}
			}
		}
	}
	return urls
}

func TestProjectImagesRetainsLatestDistinctWithoutChangingInput(t *testing.T) {
	in := []chatMsg{
		{Role: "user", Content: imageParts("Original attachments", "first", "shared")},
		{Role: "assistant", ToolCalls: []respToolCall{{ID: "000000001", Type: "function", Function: respToolCallFn{Name: "generate", Arguments: `{}`}}}},
		{Role: "tool", Content: "Generated file: data/art.png", ToolCallID: "000000001"},
		{Role: "user", Content: imageParts("Tool output", "new", "shared", "latest")},
	}
	before, _ := json.Marshal(in)
	got := projectImages(in, 3)
	after, _ := json.Marshal(in)
	if string(before) != string(after) {
		t.Fatal("projection changed the input history")
	}
	if urls := projectedImageURLs(got); !reflect.DeepEqual(urls, []string{"new", "shared", "latest"}) {
		t.Fatalf("images = %v; want latest three distinct images in original order", urls)
	}
	if countImages(got) != 3 || len(got) != len(in) {
		t.Fatalf("projection count or conversation shape changed: %+v", got)
	}
	if !reflect.DeepEqual(got[1], in[1]) || !reflect.DeepEqual(got[2], in[2]) {
		t.Fatal("projection changed tool call/result pairing")
	}
	parts := got[0].Content.([]contentPart)
	if parts[0].Text != "Original attachments" || !strings.Contains(parts[1].Text, "1 duplicate") || !strings.Contains(parts[2].Text, "1 earlier") {
		t.Fatalf("missing accurate image notices: %+v", parts)
	}
}

func TestProjectImagesUnknownLimitOnlyDeduplicates(t *testing.T) {
	in := []chatMsg{{Role: "user", Content: imageParts("Compare", "same", "same", "other")}}
	for _, limit := range []int{0, -1} {
		got := projectImages(in, limit)
		if urls := projectedImageURLs(got); !reflect.DeepEqual(urls, []string{"same", "other"}) {
			t.Fatalf("unknown limit %d lost distinct images: %v", limit, urls)
		}
		parts := got[0].Content.([]contentPart)
		if !strings.Contains(parts[len(parts)-1].Text, "retained later in this request") {
			t.Fatalf("same-message duplicate notice is inaccurate: %+v", parts)
		}
	}
	var nine []chatMsg
	for i := 0; i < 9; i++ {
		nine = append(nine, chatMsg{Role: "user", Content: imageParts("distinct", fmt.Sprint(i))})
	}
	if countImages(projectImages(nine, 0)) != 9 {
		t.Fatal("unknown model limit must not impose an arbitrary cap")
	}
}

func TestProjectImagesDoesNotClaimOmittedImageWasRetained(t *testing.T) {
	in := []chatMsg{
		{Role: "user", Content: imageParts("Old image", "old")},
		{Role: "user", Content: imageParts("Old image again", "old")},
		{Role: "user", Content: imageParts("Current image", "current")},
	}
	got := projectImages(in, 1)
	for _, message := range got[:2] {
		parts := message.Content.([]contentPart)
		if len(parts) != 2 || strings.Contains(parts[1].Text, "duplicate") || !strings.Contains(parts[1].Text, "1 earlier") {
			t.Fatalf("notice claims an omitted image remains: %+v", parts)
		}
	}
}

func TestProjectImagesPreservesOtherContentAndEmptyShapes(t *testing.T) {
	other := contentPart{Type: "other", Text: "opaque content"}
	in := []chatMsg{
		{Role: "system", Content: "Instructions"},
		{Role: "user", Content: []contentPart{other, {Type: "image_url"}, {Type: "image_url", ImageURL: &imageURLField{URL: "image"}}}},
		{Role: "assistant", Content: nil},
	}
	got := projectImages(in, 1)
	if !reflect.DeepEqual(got, in) || countImages(got) != 1 || countImages(nil) != 0 {
		t.Fatalf("unrelated content changed: %+v", got)
	}
	if projectImages(nil, 1) != nil {
		t.Fatal("nil messages must stay nil")
	}
}

func TestParseImageLimitRequiresExplicitJSONProviderError(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"direct", `{"error":{"message":"At most 8 image(s) may be provided in one prompt. (parameter=image)."}}`, 8},
		{"gateway", `{"error":{"message":"litellm.BadRequestError: OpenAIException - At most 12 image(s) may be provided in one prompt. Received Model Group=flash-next"}}`, 12},
		{"zero", `{"error":{"message":"At most 0 image(s) may be provided in one prompt"}}`, 0},
		{"plain text", `At most 8 image(s) may be provided in one prompt`, 0},
		{"malformed", `{"error":{"message":"At most 8 image(s) may be provided in one prompt"}`, 0},
		{"unrelated field", `{"message":"At most 8 image(s) may be provided in one prompt"}`, 0},
		{"wrong type", `{"error":{"message":8}}`, 0},
		{"loose count", `{"error":{"message":"8 images are unsupported"}}`, 0},
		{"different limit", `{"error":{"message":"At most 8 tool(s) may be provided in one prompt"}}`, 0},
		{"negative", `{"error":{"message":"At most -8 image(s) may be provided in one prompt"}}`, 0},
		{"leading zero", `{"error":{"message":"At most 08 image(s) may be provided in one prompt"}}`, 0},
		{"overflow", `{"error":{"message":"At most 999999999999999999999999999999 image(s) may be provided in one prompt"}}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limit, ok := parseImageLimit([]byte(tc.body))
			if limit != tc.want || ok != (tc.want > 0) {
				t.Fatalf("parseImageLimit = (%d, %v), want (%d, %v)", limit, ok, tc.want, tc.want > 0)
			}
		})
	}
}

func TestImageLimitCacheScopesIdentityAndExpires(t *testing.T) {
	c := NewClient("https://image-cache-scope.test/v1", "credential-one")
	c.setImageLimit("model", 8)
	if got := NewClient(c.baseURL, c.apiKey).getImageLimit("model"); got != 8 {
		t.Fatalf("reconstructed client lost limit: %d", got)
	}
	for _, other := range []*Client{
		NewClient("https://other-image-cache-scope.test/v1", c.apiKey),
		NewClient(c.baseURL, "credential-two"),
	} {
		if other.getImageLimit("model") != 0 {
			t.Fatal("cache leaked between endpoint/credential identities")
		}
	}
	if c.getImageLimit("another-model") != 0 {
		t.Fatal("cache leaked between models")
	}
	c.setImageLimit("model", 0)
	if c.getImageLimit("model") != 8 {
		t.Fatal("nonpositive update overwrote a valid limit")
	}
	imageLimits.Lock()
	entry := imageLimits.entries[c.imageLimitKey("model")]
	entry.expires = time.Now().Add(-time.Second)
	imageLimits.entries[c.imageLimitKey("model")] = entry
	imageLimits.Unlock()
	if c.getImageLimit("model") != 0 {
		t.Fatal("expired limit remained active")
	}
}

func TestImageLimitCacheBoundedAndConcurrent(t *testing.T) {
	c := NewClient("https://image-cache-concurrency.test/v1", "credential")
	var workers sync.WaitGroup
	for i := 0; i < imageLimitCacheSize*2; i++ {
		workers.Go(func() {
			model := fmt.Sprintf("model-%d", i)
			c.setImageLimit(model, 8)
			// Eviction may occur between these calls; both answers are valid.
			if got := c.getImageLimit(model); got != 0 && got != 8 {
				t.Errorf("unexpected cached limit: %d", got)
			}
		})
	}
	workers.Wait()
	imageLimits.Lock()
	defer imageLimits.Unlock()
	if len(imageLimits.entries) > imageLimitCacheSize {
		t.Fatalf("cache grew to %d entries", len(imageLimits.entries))
	}
}
