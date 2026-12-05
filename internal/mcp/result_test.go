package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func fixturePNG(t *testing.T) (string, []byte) {
	t.Helper()
	var output bytes.Buffer
	pixels := image.NewRGBA(image.Rect(0, 0, 2, 1))
	pixels.Set(0, 0, color.RGBA{R: 71, G: 133, B: 219, A: 255})
	if err := png.Encode(&output, pixels); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(output.Bytes()), output.Bytes()
}

func imageResponse(t *testing.T, encoded string, failed bool) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"isError": failed, "content": []map[string]any{
		{"type": "text", "text": "Desktop state before "},
		{"type": "image", "data": encoded, "mimeType": "image/png"},
		{"type": "resource_link", "uri": "https://invalid.example/not-fetched", "data": map[string]any{"future": true}},
		{"type": "text", "text": "and after."},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestMCPImagesRemainSeparateFromTextAndPreserveFailureState(t *testing.T) {
	encoded, _ := fixturePNG(t)
	for _, failed := range []bool{false, true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var request struct {
				ID json.RawMessage `json:"id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": imageResponse(t, encoded, failed)})
		}))
		client := NewClient(server.URL, "")
		result, err := client.CallToolResult(t.Context(), "capture", nil)
		if (err != nil) != failed || result.Text != "Desktop state before and after." || len(result.Images) != 1 || result.Images[0] != encoded {
			t.Fatalf("failed=%v text=%q images=%d err=%v", failed, result.Text, len(result.Images), err)
		}
		if strings.Contains(result.Text, encoded) {
			t.Fatal("image base64 was copied into the textual transcript")
		}
		if err != nil && strings.Contains(err.Error(), result.Text) {
			t.Fatal("typed failure duplicated the separately returned tool output")
		}
		legacyText, legacyErr := client.CallTool(t.Context(), "capture", nil)
		if failed {
			if legacyText != "" || legacyErr == nil || !strings.Contains(legacyErr.Error(), result.Text) {
				t.Fatal("legacy failed-tool contract changed", legacyText, legacyErr)
			}
		} else if legacyErr != nil || legacyText != result.Text {
			t.Fatal("legacy text-only contract changed", legacyText, legacyErr)
		}
		server.Close()
	}
}

func TestMCPInvalidImageNeverBecomesToolTextOrPartialVision(t *testing.T) {
	encoded, _ := fixturePNG(t)
	for name, block := range map[string]any{
		"bad base64":      map[string]any{"type": "image", "data": "not base64", "mimeType": "image/png"},
		"remote URL":      map[string]any{"type": "image", "data": "https://invalid.example/screen.png", "mimeType": "image/png"},
		"bad MIME":        map[string]any{"type": "image", "data": encoded, "mimeType": "text/html"},
		"wrong MIME":      map[string]any{"type": "image", "data": encoded, "mimeType": "image/jpeg"},
		"non-image bytes": map[string]any{"type": "image", "data": base64.StdEncoding.EncodeToString([]byte("<html>not an image</html>")), "mimeType": "image/png"},
		"non-string data": map[string]any{"type": "image", "data": 42, "mimeType": "image/png"},
	} {
		t.Run(name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{"content": []any{
				map[string]string{"type": "text", "text": "Keep the diagnostic."},
				map[string]string{"type": "image", "data": encoded, "mimeType": "image/png"}, block,
			}})
			result, err := decodeToolResult("capture", raw)
			if err == nil || result.Text != "Keep the diagnostic." || len(result.Images) != 0 || strings.Contains(result.Text, encoded) {
				t.Fatalf("unsafe malformed result: text=%q images=%d error=%v", result.Text, len(result.Images), err)
			}
		})
	}
	for _, raw := range []string{`{"content":{"type":"image","data":"private-binary"}}`, `{"content":[{"type":42,"data":"private-binary"}]}`} {
		result, err := decodeToolResult("capture", json.RawMessage(raw))
		if err == nil || strings.Contains(result.Text, "private-binary") || len(result.Images) != 0 {
			t.Fatal("malformed image envelope was exposed as text", result, err)
		}
	}
}

func TestMCPImageByteLimitsApplyBeforeVision(t *testing.T) {
	encoded, raw := fixturePNG(t)
	if _, err := validateToolImage(encoded, "image/png", len(raw)-1); err == nil {
		t.Fatal("aggregate image budget was ignored")
	}
	if _, err := validateToolImage(strings.Repeat("A", base64.StdEncoding.EncodedLen(maxToolImageBytes)+1), "image/png", maxToolImagesBytes); err == nil {
		t.Fatal("oversized encoded image was accepted")
	}
	tooLarge := append(bytes.Clone(raw), make([]byte, maxToolImageBytes+1-len(raw))...)
	if _, err := validateToolImage(base64.StdEncoding.EncodeToString(tooLarge), "image/png", maxToolImagesBytes); err == nil {
		t.Fatal("oversized decoded image was accepted")
	}
	if _, err := validateToolImage("", "image/png", maxToolImagesBytes); err == nil {
		t.Fatal("empty image was accepted")
	}
	if size, err := validateToolImage(encoded, "image/png", len(raw)); err != nil || size != len(raw) {
		t.Fatal("valid image at its remaining byte budget was rejected", size, err)
	}
}

func TestMCPTransportBoundsOversizedImageEnvelopes(t *testing.T) {
	for _, transport := range []string{"application/json", "text/event-stream"} {
		t.Run(transport, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", transport)
				if transport == "text/event-stream" {
					io.WriteString(w, "data: ")
				}
				io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"image","data":"`)
				chunk := strings.Repeat("A", 1<<20)
				for i := 0; i < 33; i++ {
					if _, err := io.WriteString(w, chunk); err != nil {
						return // The client may close the connection at its limit.
					}
				}
				io.WriteString(w, `","mimeType":"image/png"}]}}`+"\n")
			}))
			defer server.Close()
			result, err := NewClient(server.URL, "").CallToolResult(t.Context(), "capture", nil)
			if err == nil || !strings.Contains(err.Error(), "32 MiB limit") || result.Text != "" || len(result.Images) != 0 {
				t.Fatal("oversized response was not bounded before result decoding", len(result.Text), len(result.Images), err)
			}
		})
	}
}
