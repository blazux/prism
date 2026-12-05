package mcp

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"
)

// ToolResult keeps binary images out of textual tool output and truncation.
// Images uses the same raw base64 representation as the model adapters.
type ToolResult struct {
	Text   string
	Images []string
}

type toolFailureError struct{ name string }

func (e *toolFailureError) Error() string { return fmt.Sprintf("MCP tool %q failed", e.name) }

// Text-only callers retain their established error output. Multimodal callers
// already have Text separately and must not repeat a large result in Error().
func legacyToolText(result ToolResult, err error) (string, error) {
	if err != nil {
		var failure *toolFailureError
		if errors.As(err, &failure) {
			return "", fmt.Errorf("%w: %s", err, result.Text)
		}
		return "", err
	}
	return result.Text, nil
}

const (
	// Desktop captures and uploaded screenshots already use an 8 MiB limit.
	maxToolImageBytes  = 8 << 20
	maxToolImagesBytes = 16 << 20
	// This includes base64 expansion, JSON framing and ordinary textual data.
	maxMCPResponseBytes = 32 << 20
)

func decodeToolResult(name string, raw json.RawMessage) (ToolResult, error) {
	var response struct {
		Content []json.RawMessage `json:"content"`
		IsError bool              `json:"isError"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		// Do not stringify malformed image blocks: that would leak base64 back
		// into the text transcript and bypass the normal image size limits.
		return ToolResult{}, fmt.Errorf("MCP tool %q returned an invalid result", name)
	}
	var text strings.Builder
	var images []string
	total := 0
	for _, rawBlock := range response.Content {
		var block struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(rawBlock, &block); err != nil {
			return ToolResult{Text: text.String()}, fmt.Errorf("MCP tool %q returned an invalid content block", name)
		}
		switch block.Type {
		case "text":
			var content struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(rawBlock, &content); err != nil {
				return ToolResult{Text: text.String()}, fmt.Errorf("MCP tool %q returned an invalid text block", name)
			}
			text.WriteString(content.Text)
		case "image":
			var content struct {
				Data     string `json:"data"`
				MimeType string `json:"mimeType"`
			}
			if err := json.Unmarshal(rawBlock, &content); err != nil {
				return ToolResult{Text: text.String()}, fmt.Errorf("MCP tool %q returned an invalid image block", name)
			}
			size, err := validateToolImage(content.Data, content.MimeType, maxToolImagesBytes-total)
			if err != nil {
				return ToolResult{Text: text.String()}, fmt.Errorf("MCP tool %q returned an invalid image: %w", name, err)
			}
			total += size
			images = append(images, content.Data)
		}
	}
	result := ToolResult{Text: text.String(), Images: images}
	if response.IsError {
		// Failed GUI actions can still return a valid image of the resulting
		// state. Keep it so the model can recover without repeating the action.
		return result, &toolFailureError{name: name}
	}
	return result, nil
}

func validateToolImage(encoded, declared string, remaining int) (int, error) {
	if len(encoded) == 0 || len(encoded) > base64.StdEncoding.EncodedLen(maxToolImageBytes) {
		return 0, fmt.Errorf("image exceeds the 8 MiB limit or is empty")
	}
	data, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return 0, fmt.Errorf("image data must be valid base64")
	}
	if len(data) == 0 || len(data) > maxToolImageBytes {
		return 0, fmt.Errorf("image exceeds the 8 MiB limit or is empty")
	}
	if len(data) > remaining {
		return 0, fmt.Errorf("images exceed the 16 MiB tool result limit")
	}
	mediaType, _, err := mime.ParseMediaType(declared)
	if err != nil {
		return 0, fmt.Errorf("image MIME type is invalid")
	}
	switch mediaType {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
	default:
		return 0, fmt.Errorf("image MIME type is not supported")
	}
	if http.DetectContentType(data) != mediaType {
		return 0, fmt.Errorf("image bytes do not match the declared MIME type")
	}
	return len(data), nil
}
