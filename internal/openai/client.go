// Package openai implements an OpenAI-compatible chat backend, usable against
// SGLang, vLLM, TGI, LM Studio, llama.cpp, OpenAI or OpenRouter. It satisfies
// ollama.Backend by translating PRISM's wire-neutral ollama.* types to and from
// the OpenAI /v1 wire format (SSE streaming, fragmented tool-call deltas,
// reasoning_content). PRISM keeps the ollama.* types as the canonical pivot.
package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"prism/internal/httpguard"
	"prism/internal/ollama"
)

// defaultMaxTokens caps generation for one turn when the caller asks for no
// specific ceiling. It has to clear the longest legitimate answer — a whole
// widget, a long note — while still cutting off a model that has stopped
// converging. vLLM's own default is max_model_len minus the prompt (~242k on
// fleet-qwen35b), i.e. over an hour of streaming before the request ends by
// itself; hitting this cap instead ends the turn with finish_reason "length",
// which surfaces as a truncated answer rather than a dead chat.
const defaultMaxTokens = 16384

// reasoningEffort is the fallback for compatible servers and known native
// reasoning models. It is never added to native non-reasoning models. gpt-oss (and
// other harmony/o-series-style models) otherwise default to heavy reasoning and
// can burn the ENTIRE max_tokens budget in the reasoning channel without ever
// emitting a final message — the request comes back with finish_reason "length"
// and empty content, which reads as a dead turn (measured 2026-08-22: gpt-oss
// on a 6k-token prompt, so NOT a context problem — pure reasoning overflow).
// "medium" makes it reason briefly (~500 chars) and answer within ~1.3k tokens.
// Empty or "none" omits the field (for backends that reject it; LiteLLM's
// drop_params also drops it harmlessly for models that don't know it).
var reasoningEffort = func() string {
	if v, ok := os.LookupEnv("OPENAI_REASONING_EFFORT"); ok {
		if v == "none" {
			return ""
		}
		return v
	}
	return "medium"
}()

// No penalty is applied by default, and this is not an oversight.
//
// A presence_penalty of 0.3 was tried against fleet-qwen35b (vLLM, GB10/sm_121)
// on 2026-07-16 and killed the engine on the first request carrying it:
// apply_penalties → "CUDA error: device-side assert triggered" → EngineDeadError,
// taking the whole server down. The penalty kernel is only reached when a penalty
// is non-zero, which is why that box served for 20h without touching it. Sending
// one by default would therefore kill the model on every chat turn.
//
// Options.PresencePenalty still exists for callers on a backend known to handle
// it (Ollama does). Do not wire a default here without re-testing on the box that
// will actually serve it. The max-token cap is the loop backstop instead.

// responseHeaderTimeout bounds the wait for the response head only, never the
// body — an SSE stream may then run as long as it likes. It covers the window
// where the prompt is queued and prefilled, so an upstream that accepts the
// connection and goes quiet fails loudly instead of hanging forever.
const responseHeaderTimeout = 3 * time.Minute

type Client struct {
	baseURL    string // includes the /v1 suffix, e.g. http://host:30000/v1
	apiKey     string // optional; local SGLang/vLLM usually need none
	httpClient *http.Client
}

// NewClient builds an OpenAI-compatible client. baseURL should point at the /v1
// root (a trailing slash is tolerated). apiKey may be empty.
func NewClient(baseURL, apiKey string) *Client {
	// Cloned from the default transport to keep ProxyFromEnvironment: deployments
	// behind a corporate proxy reach the gateway through it.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = responseHeaderTimeout
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		// No client-wide timeout: it would also cap the streamed body.
		httpClient: &http.Client{Timeout: 0, Transport: tr, CheckRedirect: httpguard.SameOriginRedirect},
	}
}

func (c *Client) auth(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
}

// ---- request translation -------------------------------------------------

type chatRequest struct {
	StreamOptions       map[string]bool `json:"stream_options,omitempty"`
	Model               string          `json:"model"`
	Messages            []chatMsg       `json:"messages"`
	Tools               []chatTool      `json:"tools,omitempty"`
	Stream              bool            `json:"stream"`
	Temperature         float64         `json:"temperature,omitempty"`
	MaxTokens           int             `json:"max_tokens,omitempty"`
	MaxCompletionTokens int             `json:"max_completion_tokens,omitempty"`
	// Pointer so an explicit 0 (penalty off) still reaches the backend instead of
	// being dropped by omitempty and silently replaced by the default.
	PresencePenalty *float64 `json:"presence_penalty,omitempty"`
	TopP            *float64 `json:"top_p,omitempty"`
	TopK            *int     `json:"top_k,omitempty"`
	// Qwen/SGLang convention for turning extended reasoning off. Passes through
	// LiteLLM unharmed; ignored by backends that don't know it.
	ChatTemplateKwargs map[string]any `json:"chat_template_kwargs,omitempty"`
	// Reasoning budget. The accepted set is model-specific (gpt-oss: low/medium/
	// high; Qwen3.8-Flash-Next: low/medium/xhigh). Per-request value first
	// (Settings › Agent / group config), else the process-wide reasoningEffort.
	ReasoningEffort      string `json:"reasoning_effort,omitempty"`
	PromptCacheKey       string `json:"prompt_cache_key,omitempty"`
	PromptCacheRetention string `json:"prompt_cache_retention,omitempty"`
}

type chatMsg struct {
	Role       string         `json:"role"`
	Content    interface{}    `json:"content,omitempty"` // string, or []part for images
	ToolCalls  []respToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type chatTool struct {
	Type     string              `json:"type"`
	Function ollama.ToolFunction `json:"function"`
}

type contentPart struct {
	Type     string         `json:"type"`
	Text     string         `json:"text,omitempty"`
	ImageURL *imageURLField `json:"image_url,omitempty"`
}

type imageURLField struct {
	URL string `json:"url"`
}

func imageDataURL(data string) string {
	mediaType := "image/jpeg" // Retain legacy inputs whose format cannot be identified.
	header := data
	// Detect the format without allocating another full screenshot per message.
	if limit := base64.StdEncoding.EncodedLen(512); len(header) > limit {
		header = header[:limit]
	}
	if decoded, err := base64.StdEncoding.DecodeString(header); err == nil {
		switch detected := http.DetectContentType(decoded); detected {
		case "image/jpeg", "image/png", "image/gif", "image/webp":
			mediaType = detected
		}
	}
	return "data:" + mediaType + ";base64," + data
}

// buildMessages converts the pivot history to OpenAI shape. OpenAI strictly
// requires that every assistant tool_call carries an id and every subsequent
// tool result references it via tool_call_id. PRISM's history doesn't track
// ids, so we synthesise them here: assistant tool_calls get sequential ids and
// each following tool message is matched, in order, to the pending ids.
func buildMessages(in []ollama.Message) []chatMsg {
	out := make([]chatMsg, 0, len(in))
	var pending []string // tool_call ids awaiting a tool result, FIFO
	seq := 0

	// The OpenAI wire format only allows images on user/system messages, never on
	// tool results — so a tool that returns a screenshot (e.g. the widget
	// auto-preview) would silently lose its image and the model would "inspect" a
	// picture that never arrived. Collect any tool-result images and flush them as
	// one following user message, emitted only once a run of tool results ends, so
	// the image message never splits a batch of parallel tool_call answers (which
	// strict servers reject).
	var toolImages []string
	flushToolImages := func() {
		if len(toolImages) == 0 {
			return
		}
		parts := []contentPart{{Type: "text", Text: "[Image output from the tool call(s) above:]"}}
		for _, img := range toolImages {
			parts = append(parts, contentPart{
				Type:     "image_url",
				ImageURL: &imageURLField{URL: imageDataURL(img)},
			})
		}
		out = append(out, chatMsg{Role: "user", Content: parts})
		toolImages = nil
	}

	for _, m := range in {
		if m.Role != "tool" {
			flushToolImages() // close out buffered tool-result images before any non-tool message
		}
		switch m.Role {
		case "assistant":
			cm := chatMsg{Role: "assistant"}
			if m.Content != "" {
				cm.Content = m.Content
			}
			for _, tc := range m.ToolCalls {
				seq++
				// Mistral (mistral-common) requires tool_call ids to match
				// [a-zA-Z0-9] with an exact length of 9 — "call_1" is rejected.
				// 9 zero-padded digits satisfies every backend's format.
				id := fmt.Sprintf("%09d", seq)
				pending = append(pending, id)
				cm.ToolCalls = append(cm.ToolCalls, respToolCall{
					ID:   id,
					Type: "function",
					Function: respToolCallFn{
						Name:      tc.Function.Name,
						Arguments: string(tc.Function.Arguments),
					},
				})
			}
			out = append(out, cm)
		case "tool":
			if len(pending) == 0 {
				// Orphaned tool result — its originating assistant tool_call was
				// summarized or truncated out of the replayed history. A tool
				// message with no matching tool_call id is rejected outright by
				// strict servers (mistral-common: "tool_call_id must be provided
				// for tool messages"), so drop it rather than emit a dangling one.
				// The summary already carries that older context.
				continue
			}
			id := pending[0]
			pending = pending[1:]
			out = append(out, chatMsg{Role: "tool", Content: m.Content, ToolCallID: id})
			toolImages = append(toolImages, m.Images...) // re-attached as a user message once this run of tool results ends
		default: // system, user
			if len(m.Images) > 0 {
				parts := []contentPart{{Type: "text", Text: m.Content}}
				for _, img := range m.Images {
					parts = append(parts, contentPart{
						Type:     "image_url",
						ImageURL: &imageURLField{URL: imageDataURL(img)},
					})
				}
				out = append(out, chatMsg{Role: m.Role, Content: parts})
			} else {
				out = append(out, chatMsg{Role: m.Role, Content: m.Content})
			}
		}
	}
	flushToolImages() // history may end on a tool result carrying a screenshot (the live turn's own preview)
	return out
}

// ---- streaming response --------------------------------------------------

type respToolCall struct {
	Index    int            `json:"index,omitempty"`
	ID       string         `json:"id,omitempty"`
	Type     string         `json:"type,omitempty"`
	Function respToolCallFn `json:"function"`
}

type respToolCallFn struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

type streamUsage struct {
	Prompt        *int64 `json:"prompt_tokens"`
	Completion    *int64 `json:"completion_tokens"`
	PromptDetails struct {
		Cached *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionDetails struct {
		Reasoning *int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u *streamUsage) usage() *ollama.Usage {
	if u == nil {
		return nil
	}
	return &ollama.Usage{InputTokens: u.Prompt, OutputTokens: u.Completion, CacheReadTokens: u.PromptDetails.Cached, ReasoningTokens: u.CompletionDetails.Reasoning}
}

type streamChunk struct {
	Usage       *streamUsage    `json:"usage"`
	Error       json.RawMessage `json:"error"`
	ServiceTier string          `json:"service_tier"`
	Choices     []struct {
		Delta struct {
			Content          string         `json:"content"`
			ReasoningContent string         `json:"reasoning_content"`
			Reasoning        string         `json:"reasoning"` // some vLLM builds (Qwen3.5+DFlash) emit "reasoning" instead
			ToolCalls        []respToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
}

// toolAccumulator reassembles tool-call deltas that arrive fragmented across
// SSE chunks, keyed by their stream index.
type toolAccumulator struct {
	order []int
	byIdx map[int]*respToolCallFn
}

func newToolAccumulator() *toolAccumulator {
	return &toolAccumulator{byIdx: map[int]*respToolCallFn{}}
}

func (t *toolAccumulator) add(deltas []respToolCall) {
	for _, d := range deltas {
		acc, ok := t.byIdx[d.Index]
		if !ok {
			acc = &respToolCallFn{}
			t.byIdx[d.Index] = acc
			t.order = append(t.order, d.Index)
		}
		if d.Function.Name != "" {
			acc.Name = d.Function.Name
		}
		acc.Arguments += d.Function.Arguments
	}
}

func (t *toolAccumulator) result() []ollama.ToolCall {
	if len(t.order) == 0 {
		return nil
	}
	calls := make([]ollama.ToolCall, 0, len(t.order))
	for _, idx := range t.order {
		acc := t.byIdx[idx]
		args := acc.Arguments
		argumentError := ""
		if args == "" {
			args = "{}"
		}
		var object map[string]json.RawMessage
		if json.Unmarshal([]byte(args), &object) != nil || object == nil {
			// Keep history replayable without turning a truncated write/delete into
			// an executable call with default arguments. Do not log raw credentials.
			log.Printf("[openai] rejecting tool call %q: arguments are not a complete JSON object", acc.Name)
			argumentError = "Tool arguments were invalid or incomplete JSON. No action was performed. Retry with a complete JSON object."
			args = "{}"
		}
		calls = append(calls, ollama.ToolCall{
			Function: ollama.ToolCallFunction{
				Name:          acc.Name,
				Arguments:     json.RawMessage(args),
				ArgumentError: argumentError,
			},
		})
	}
	return calls
}

// postChatWithRetry issues the streaming chat POST, retrying transient failures
// (connection errors like "no route to host"/refused/reset, or 502/503/504)
// with exponential backoff. It only retries the initial request — before any
// token is read — so nothing is ever streamed twice. This keeps a momentary
// network blip to the backend (common on a flaky link to a DGX Spark) from
// aborting a long agent turn. Non-transient statuses (4xx) and success are
// returned to the caller as-is; context cancellation stops retrying.
// retryBaseBackoff is the first retry delay (doubled each attempt); a package
// var so tests can shrink it.
var retryBaseBackoff = time.Second

func (c *Client) postChatWithRetry(ctx context.Context, body []byte) (*http.Response, error) {
	const maxAttempts = 4
	backoff := retryBaseBackoff
	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, "POST", c.baseURL+"/chat/completions", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		c.auth(req)

		resp, err := httpguard.Do(c.httpClient, req)
		if err == nil {
			ollama.ObserveHTTPStatus(ctx, resp.StatusCode)
			switch resp.StatusCode {
			case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
				// Backend up but not ready — treat as transient.
				b, _ := bufio.NewReader(resp.Body).ReadString('\x00')
				resp.Body.Close()
				lastErr = fmt.Errorf("openai backend returned %d: %s", resp.StatusCode, strings.TrimSpace(b))
			default:
				return resp, nil // success (200) or a non-transient status the caller handles
			}
		} else if errors.Is(err, httpguard.ErrRedirect) {
			return nil, err
		} else {
			lastErr = err // dial/connection failure
		}

		if attempt == maxAttempts || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
	}

	if lastErr == nil {
		lastErr = ctx.Err()
	}
	return nil, lastErr
}

func (c *Client) Chat(ctx context.Context, req ollama.ChatRequest, out chan<- ollama.StreamEvent) {
	officialOpenAI := c.officialOpenAI()
	payload := chatRequest{
		StreamOptions: map[string]bool{"include_usage": true},
		Model:         req.Model,
		Messages:      projectImages(buildMessages(req.Messages), c.getImageLimit(req.Model)),
		Stream:        true,
		Temperature:   req.Options.Temperature,
		MaxTokens:     req.Options.NumPredict,
		TopP:          req.Options.TopP,
	}
	// top_k is supported by compatible self-hosted endpoints, not OpenAI's API.
	if !officialOpenAI {
		payload.TopK = req.Options.TopK
	}
	if payload.MaxTokens <= 0 {
		payload.MaxTokens = defaultMaxTokens
	}
	// Only ever sent when a caller explicitly asks for it — see the note above.
	if pp := req.Options.PresencePenalty; pp != 0 {
		payload.PresencePenalty = &pp
	}
	if officialOpenAI {
		if err := configureOfficialRequest(&payload, req); err != nil {
			out <- ollama.StreamEvent{Err: err}
			return
		}
		c.configurePromptCache(&payload, req)
	} else if req.NoThinking || (req.EnableThinking != nil && !*req.EnableThinking) {
		// The explicit gateway extension is for compatible servers. A native API
		// has no such boolean and unknown model capabilities cannot imply "none".
		payload.ChatTemplateKwargs = map[string]any{"enable_thinking": false}
	} else {
		if req.EnableThinking != nil {
			payload.ChatTemplateKwargs = map[string]any{"enable_thinking": *req.EnableThinking}
		}
		if effort := req.ReasoningEffort; effort != "" {
			// The caller's choice (Settings › Agent, or a group's shared-agent config).
			payload.ReasoningEffort = effort
		} else if reasoningEffort != "" {
			// Cap reasoning so the model can't spend the whole generation budget
			// thinking and return empty content. Not set for voice/no-thinking turns.
			payload.ReasoningEffort = reasoningEffort
		}
	}
	for _, t := range req.Tools {
		payload.Tools = append(payload.Tools, chatTool{Type: "function", Function: t.Function})
	}

	body, err := json.Marshal(payload)
	if err != nil {
		out <- ollama.StreamEvent{Err: fmt.Errorf("marshal: %w", err)}
		return
	}

	resp, err := c.postChatWithRetry(ctx, body)
	if err != nil {
		out <- ollama.StreamEvent{Err: fmt.Errorf("http: %w", err)}
		return
	}
	// Compatible servers may disclose an image cap only when rejecting a prompt.
	// Adapt the outgoing copy and retry once, before reading any generated token.
	// This cannot repeat a tool action or alter the archived conversation. The
	// stream_options fallback can happen in either order with that rejection.
	imageRetried := false
	for resp.StatusCode == 400 || resp.StatusCode == 422 {
		rejected, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		message := strings.ToLower(string(rejected))
		limit, hasImageLimit := parseImageLimit(rejected)
		if readErr == nil && !imageRetried && hasImageLimit && countImages(payload.Messages) > limit {
			before := countImages(payload.Messages)
			payload.Messages = projectImages(buildMessages(req.Messages), limit)
			c.setImageLimit(req.Model, limit)
			imageRetried = true
			log.Printf("[openai] model=%q image_limit=%d: retrying with %d of %d images", req.Model, limit, countImages(payload.Messages), before)
		} else if readErr == nil && payload.StreamOptions != nil && strings.Contains(message, "stream_options") && (strings.Contains(message, "unsupported") || strings.Contains(message, "unknown") || strings.Contains(message, "extra") || strings.Contains(message, "unrecognized")) {
			payload.StreamOptions = nil
		} else {
			resp.Body = io.NopCloser(bytes.NewReader(rejected))
			break
		}
		body, err = json.Marshal(payload)
		if err != nil {
			out <- ollama.StreamEvent{Err: fmt.Errorf("marshal: %w", err)}
			return
		}
		resp, err = c.postChatWithRetry(ctx, body)
		if err != nil {
			out <- ollama.StreamEvent{Err: err}
			return
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b, _ := bufio.NewReader(resp.Body).ReadString('\x00')
		out <- ollama.StreamEvent{Err: fmt.Errorf("openai backend returned %d: %s", resp.StatusCode, strings.TrimSpace(b))}
		return
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	tools := newToolAccumulator()
	finish := ""
	ended := false
	var usage *ollama.Usage
	serviceTier := ""
	streamed := false // set once any chunk arrives, so a later read error is a mid-stream cut, not a failure to start

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			out <- ollama.StreamEvent{Err: ctx.Err(), DoneReason: "interrupted", Usage: usage}
			return
		default:
		}

		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[len("data:"):])
		if string(data) == "[DONE]" {
			ended = true
			break
		}

		var chunk streamChunk
		if err := json.Unmarshal(data, &chunk); err != nil {
			continue
		}
		if chunk.ServiceTier != "" {
			serviceTier = chunk.ServiceTier
		}
		if chunk.Usage != nil {
			usage = chunk.Usage.usage()
		}
		if officialOpenAI && usage != nil {
			usage.PricingProvider = "openai"
			usage.ServiceTier = serviceTier
		}
		if len(chunk.Error) > 0 && string(bytes.TrimSpace(chunk.Error)) != "null" {
			var providerError struct {
				Message string `json:"message"`
			}
			message := "provider reported an error"
			if json.Unmarshal(chunk.Error, &providerError) == nil && strings.TrimSpace(providerError.Message) != "" {
				message = providerError.Message
			}
			// An error envelope invalidates this completion, even if a preceding
			// delta already supplied tool arguments or a finish reason.
			out <- ollama.StreamEvent{Err: fmt.Errorf("openai stream error: %s", message), DoneReason: "interrupted", Usage: usage}
			return
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		ch := chunk.Choices[0]
		streamed = true
		if think := ch.Delta.ReasoningContent; think != "" {
			out <- ollama.StreamEvent{Thinking: think}
		} else if ch.Delta.Reasoning != "" {
			out <- ollama.StreamEvent{Thinking: ch.Delta.Reasoning}
		}
		if ch.Delta.Content != "" {
			out <- ollama.StreamEvent{Content: ch.Delta.Content}
		}
		if len(ch.Delta.ToolCalls) > 0 {
			tools.add(ch.Delta.ToolCalls)
		}
		if ch.FinishReason != nil {
			finish = *ch.FinishReason
		}
	}

	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			out <- ollama.StreamEvent{Err: ctx.Err(), DoneReason: "interrupted", Usage: usage}
			return
		}
		// A mid-stream cut (a proxy's idle/response timeout, a dropped connection, a
		// network reset) surfaces here as "unexpected EOF". If tokens already arrived
		// they were emitted above, so finalize the turn with that partial content plus
		// any accumulated tool calls instead of failing it: the partial answer stays in
		// history (so a follow-up "continue" has the context) and the user sees it,
		// rather than a cryptic "scan: unexpected EOF" that discards the whole turn.
		// A cut *before* any chunk is a genuine failure the caller/retry must still see.
		if !streamed {
			out <- ollama.StreamEvent{Err: fmt.Errorf("scan: %w", err), DoneReason: "interrupted", Usage: usage}
			return
		}
		log.Printf("[openai] stream cut mid-response (%v) — finalizing partial turn, model %q", err, req.Model)
		out <- ollama.StreamEvent{ToolCalls: tools.result(), Done: true, DoneReason: "interrupted", Usage: usage}
		return
	}
	// An HTTP EOF without a protocol terminator is an interrupted generation.
	if finish == "" && !ended {
		out <- ollama.StreamEvent{ToolCalls: tools.result(), Done: true, DoneReason: "interrupted", Usage: usage}
		return
	}
	// "length" means the model was still going when it hit the cap: either a
	// genuinely huge answer, or a model looping instead of stopping. Both leave a
	// truncated turn behind, so say so rather than let it look like a clean stop.
	if finish == "length" {
		log.Printf("openai: generation hit the %d-token cap (truncated turn) — model %q", payload.MaxTokens, req.Model)
	}

	out <- ollama.StreamEvent{ToolCalls: tools.result(), Done: true, DoneReason: finish, Usage: usage}
}

// ContextBudgetChars returns 0: an OpenAI-compatible server (vLLM/SGLang/LiteLLM)
// owns its own context sizing and truncates server-side, so the agent's live
// compaction need not enforce a token-derived cap on this backend's behalf.
func (c *Client) ContextBudgetChars() int { return 0 }

// ---- models / health -----------------------------------------------------

// ModelCatalogError carries only the HTTP status. Provider error bodies may
// contain credentials or other private data and are not public diagnostics.
type ModelCatalogError struct {
	StatusCode int
}

func (e *ModelCatalogError) Error() string {
	return fmt.Sprintf("model list returned HTTP %d", e.StatusCode)
}

func (c *Client) ListModels(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", c.baseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	c.auth(req)

	resp, err := httpguard.Do(c.httpClient, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &ModelCatalogError{StatusCode: resp.StatusCode}
	}

	var result struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	if result.Data == nil {
		return nil, fmt.Errorf("model list response missing data")
	}
	names := make([]string, len(result.Data))
	for i, m := range result.Data {
		names[i] = m.ID
	}
	return names, nil
}

func (c *Client) Ping(ctx context.Context) error {
	_, err := c.ListModels(ctx)
	return err
}
