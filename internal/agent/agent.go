package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"prism/internal/memory"
	"prism/internal/ollama"
	"prism/internal/timeprefs"
	"prism/internal/workspace"
)

type Event struct {
	Usage     *ModelUsage     `json:"usage,omitempty"`
	Type      string          `json:"type"`
	Content   string          `json:"content,omitempty"`
	Tool      string          `json:"tool,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	Output    string          `json:"output,omitempty"`
	ID        string          `json:"id,omitempty"`
	Title     string          `json:"title,omitempty"`
	Path      string          `json:"path,omitempty"`
	Cols      int             `json:"cols,omitempty"`
	Height    int             `json:"height,omitempty"`
	Images    []string        `json:"images,omitempty"`
	ImageURLs []string        `json:"image_urls,omitempty"`
	IsError   bool            `json:"is_error,omitempty"` // tool_result: the tool failed (Output holds the error text)
}

const (
	// defaultSessionID is used for single-user deployments.
	defaultSessionID = "default"
	// telegramSessionID is the reserved session for the Telegram bridge.
	telegramSessionID = "telegram"
)

// Fallback for a provider with unknown context capacity. An explicit env value
// remains an operator ceiling; otherwise known models use their own window.
var liveContextCharBudget = func() int {
	if v := os.Getenv("LIVE_CONTEXT_CHAR_BUDGET"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 150_000
}()

// historyReplayMaxMessages caps how many stored rows a fresh Agent replays from
// conversation_history (see loadHistoryFromDB). A channel session (a Webex
// space, an in-app group room) is never reset and rebuilds its Agent on EVERY
// message, so an unbounded read meant each message paid for the entire history
// of the space — a cost that only ever grows. The character budget below is
// what actually decides how much reaches the model; this cap is what stops the
// read itself, and the compaction pass that follows it, from scaling with the
// age of the room. Override via HISTORY_REPLAY_MAX_MESSAGES.
var historyReplayMaxMessages = func() int {
	if v := os.Getenv("HISTORY_REPLAY_MAX_MESSAGES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 200
}()

// historyTruncatedNote stands in for the rows the replay cap left out. Honest
// like the compaction note: the model is told the details are gone rather than
// being left to assume it can see the whole conversation.
const historyTruncatedNote = "[Older messages in this conversation were not replayed — only the most recent ones are in your context. If something from earlier matters, ask instead of guessing.]"

// num_ctx now lives with the Ollama client (ollama.NumCtx), which both sets it
// on requests and derives the history budget from it via ContextBudgetChars —
// see effectiveHistoryBudget below.

type Agent struct {
	promptCacheMu        sync.Mutex
	promptCacheKey       systemPromptPrefixKey
	promptCache          string
	location             *time.Location
	ollama               ollama.Backend
	executor             *ToolExecutor
	model                string
	histMu               sync.Mutex // guards history, toolSeq and historyLoaded (Chat goroutine vs WS read pump: InjectNote, ResetHistory, SetSession)
	history              []ollama.Message
	pendingPersisted     []ollama.Message // external facts, merged between turns
	modelContextTokens   int
	modelMaxOutputTokens int
	contextOverheadChars int
	contextCharsPerToken float64
	toolSeq              int // monotonically increasing tool call ID across all iterations
	disabledTools        []string
	ragCtxFn             func() string                                  // returns live RAG context block for system prompt
	mcpCtxFn             func() string                                  // returns MCP servers context block for system prompt
	userProfileFn        func() string                                  // returns full user profile for system prompt injection
	skillsCtxFn          func() string                                  // returns saved-skills index for system prompt
	servicesCtxFn        func() string                                  // returns the live index of agent-deployed docker services
	viewCtxFn            func() string                                  // returns what the user is currently looking at
	globalCtxFn          func() string                                  // global assistant: overview of all workspaces
	learningsCtxFn       func(ctx context.Context, query string) string // searches agent-learnings RAG for relevant past lessons
	memStore             *memory.Store
	usageRecorder        UsageRecorder // independent of history storage for ephemeral subagents
	usageScope           string
	sessionID            string
	personality          string // this session's own editable section (the adaptation, or the base for the default session)
	basePersonality      string // default personality prepended for non-default sessions (layered model)
	agentName            string // optional global agent name injected into the prompt
	// limits are the per-turn budget (iteration cap, extended reasoning) loaded
	// from config by loadProfile each turn; limitsOverride is set by headless
	// callers (the group's shared agent) whose config lives elsewhere and wins
	// field by field over the config values. See Limits.
	limits              Limits
	limitsOverride      Limits
	turnThinking        bool   // resolved by Chat at turn start; read where requests are built
	turnReasoningEffort string // idem
	// Manual tool approval (dashboard only). approvalNeededFn reads the live
	// toggle at every tool call, so flipping it mid-turn applies to the next
	// call; awaitApprovalFn blocks until the user's verdict (or ctx cancel).
	// Both nil on headless surfaces (cron, Telegram, Webex…) = auto-approve.
	approvalNeededFn  func() bool
	awaitApprovalFn   func(ctx context.Context, toolID string) bool
	prepareApprovalFn func(string)
	historyLoaded     bool // true after first DB load
	// historyGen counts every external mutation of history (InjectNote,
	// ResetHistory, SetSession, ReloadStoredHistory) — bumped under histMu. compactLiveContextIfNeeded
	// captures it before releasing the lock for its ~20s best-effort LLM
	// summarization call, then checks it again before applying the compacted
	// result: if a concurrent history mutation landed in
	// that window, the generation no longer matches and the stale compaction
	// is discarded instead of clobbering what changed in the meantime.
	historyGen int
	// compactMu serializes live-context compaction passes: a proactive
	// background pass (end of turn) and the next turn's foreground check must
	// never summarize the same span twice. Always taken BEFORE histMu, never
	// while holding it.
	compactMu sync.Mutex
	// channel is the surface this turn arrives from ("" = dashboard/browser,
	// "voice" = a phone call docked from Vox). It changes the *form* of the reply
	// (spoken, short, no markup) and disables extended reasoning — never the
	// agent's identity, which stays the same across channels.
	channel string
	// chatBlind is true when the selected conversation model cannot accept image
	// parts. Tool previews are captioned by the executor in this mode; user
	// attachments are kept as a textual notice instead of breaking the request.
	chatBlind bool
}

// Limits bounds one turn of the agent loop. Zero values mean "not set": the
// config value applies, then the built-in default.
type Limits struct {
	// MaxIterations caps the number of model calls in one turn (each tool call
	// costs one). 0 = config / DefaultMaxIterations.
	MaxIterations int
	// Thinking controls extended reasoning (<think> / reasoning channel) for
	// backends that expose the switch. nil = config / on.
	Thinking *bool
	// LeanPrompt picks the lean system-prompt profile (for frontier models:
	// drops the small-model scaffolding — see the prompt-profiles comment in
	// prompt.go). nil = config / guided.
	LeanPrompt    *bool
	PromptProfile string
	// ReasoningEffort bounds the reasoning budget of thinking models
	// ("low"/"medium"/"high"/"xhigh"). "" = config / server default
	// (OPENAI_REASONING_EFFORT).
	ReasoningEffort string
	// HistoryBudgetChars caps how much conversation is replayed to the model on
	// every call, in characters. Only ever LOWERS the effective budget (see
	// effectiveHistoryBudget) — a channel agent must not be able to ask for
	// more context than the backend can take. 0 = deployment default.
	HistoryBudgetChars int
}

const (
	DefaultMaxIterations = 75
	MinMaxIterations     = 10
	MaxMaxIterations     = 500
)

// ClampIterations bounds a requested iteration cap; 0 stays 0 ("use default").
func ClampIterations(n int) int {
	switch {
	case n <= 0:
		return 0
	case n < MinMaxIterations:
		return MinMaxIterations
	case n > MaxMaxIterations:
		return MaxMaxIterations
	}
	return n
}

// ReasoningEfforts lists the reasoning_effort values Settings may pick from.
// Which ones a given model accepts is up to the backend (gpt-oss: low/medium/
// high; Qwen3.8-Flash-Next: low/medium/xhigh) — an unsupported value comes back
// as the backend's own error, which is the honest signal to pick another.
var ReasoningEfforts = []string{"low", "medium", "high", "xhigh"}

// NormalizeReasoningEffort maps user input onto ReasoningEfforts; anything else
// (including empty) is "" = use the server default.
func NormalizeReasoningEffort(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	for _, v := range ReasoningEfforts {
		if s == v {
			return v
		}
	}
	return ""
}

// SetLimits overrides the config-derived turn limits for this agent. Used by
// headless runs of a group's shared agent, whose budget is set by the group
// admin in room_config rather than in a user's config scope.
func (a *Agent) SetLimits(l Limits) { a.limitsOverride = l }

// SetChatBlind marks the selected chat model as text-only. This is separate
// from the executor's preview setting because user attachments are assembled
// by Agent.Chat itself.
func (a *Agent) SetChatBlind(blind bool) { a.chatBlind = blind }

// effectiveLimits resolves override → config → default.
func (a *Agent) effectiveLimits() (maxIter int, thinking bool) {
	maxIter = a.limitsOverride.MaxIterations
	if maxIter == 0 {
		maxIter = a.limits.MaxIterations
	}
	if maxIter == 0 {
		maxIter = DefaultMaxIterations
	}
	thinking = true
	switch {
	case a.limitsOverride.Thinking != nil:
		thinking = *a.limitsOverride.Thinking
	case a.limits.Thinking != nil:
		thinking = *a.limits.Thinking
	}
	return maxIter, thinking
}

// promptProfile resolves the prompt profile the same way effectiveLimits resolves
// the budget: override → config → guided (false). Guided is the deliberate
// default: a Prism deployment normally runs a small local model (Ollama/vLLM),
// and lean is the marginal case a user opts into by hand.
func (a *Agent) promptProfile() string {
	if memory.ValidPromptProfile(a.limitsOverride.PromptProfile) {
		return a.limitsOverride.PromptProfile
	}
	if a.limitsOverride.LeanPrompt != nil {
		return memory.ResolvePromptProfile("", *a.limitsOverride.LeanPrompt)
	}
	if memory.ValidPromptProfile(a.limits.PromptProfile) {
		return a.limits.PromptProfile
	}
	return memory.ResolvePromptProfile("", a.limits.LeanPrompt != nil && *a.limits.LeanPrompt)
}

// reasoningEffort resolves the reasoning budget the same way: override →
// config → "" (the backend's default applies).
func (a *Agent) reasoningEffort() string {
	if a.limitsOverride.ReasoningEffort != "" {
		return a.limitsOverride.ReasoningEffort
	}
	return a.limits.ReasoningEffort
}

// SetChannel declares the surface the next turn comes from. See Agent.channel.
func (a *Agent) SetChannel(ch string) { a.channel = ch }

// SetApprovalFns wires manual tool approval: needed is consulted before every
// tool call, await blocks for the user's verdict on one call. See the fields.
func (a *Agent) SetApprovalFns(needed func() bool, await func(context.Context, string) bool, prepare ...func(string)) {
	a.approvalNeededFn = needed
	a.awaitApprovalFn = await
	if len(prepare) > 0 {
		a.prepareApprovalFn = prepare[0]
	}
}

// voiceChannel is the phone surface (Prism Vox → Prism).
const voiceChannel = "voice"

// SetRAGContextFn registers a callback that returns the RAG collections section
// to inject into the system prompt on every chat turn.
func (a *Agent) SetRAGContextFn(fn func() string) { a.ragCtxFn = fn }

// SetMCPContextFn registers a callback that returns the MCP servers section
// to inject into the system prompt on every chat turn.
func (a *Agent) SetMCPContextFn(fn func() string) { a.mcpCtxFn = fn }

// SetUserProfileFn registers a callback that returns the full user profile to
// inject into the system prompt on every chat turn.
func (a *Agent) SetUserProfileFn(fn func() string) { a.userProfileFn = fn }

// SetSkillsContextFn registers a callback that returns the saved-skills index
// to inject into the system prompt on every chat turn.
func (a *Agent) SetSkillsContextFn(fn func() string) { a.skillsCtxFn = fn }

// SetServicesContextFn registers a callback that returns a live index of the
// docker services the agent has deployed (name, status, purpose), injected into
// the system prompt so the agent always knows what it is running rather than
// guessing.
func (a *Agent) SetServicesContextFn(fn func() string) { a.servicesCtxFn = fn }

// SetViewContextFn registers a callback that returns a description of what the
// user is currently looking at (which app/workspace, the open email/note…), so
// "summarize this" / "reply to it" resolve without the user spelling it out.
func (a *Agent) SetViewContextFn(fn func() string) { a.viewCtxFn = fn }

// SetGlobalContextFn registers a callback that returns an overview of every
// workspace. It is only wired for the global "Assistant" session — the soft
// partition: per-workspace agents don't get cross-workspace visibility.
func (a *Agent) SetGlobalContextFn(fn func() string) { a.globalCtxFn = fn }

// SetLearningsCtxFn registers a callback that searches the agent-learnings RAG
// collection and returns relevant past lessons for the current query.
func (a *Agent) SetLearningsCtxFn(fn func(ctx context.Context, query string) string) {
	a.learningsCtxFn = fn
}

// InjectNote appends a user-role message to the conversation history and saves it
// to the DB. Use this to inform the agent of UI-driven events (e.g. widget deleted
// by the user) so its context stays accurate across turns.
func (a *Agent) InjectNote(content string) {
	msg := ollama.Message{Role: "user", Content: content}
	msg.DBID = a.saveMessageToDB(context.Background(), msg)
	a.histMu.Lock()
	a.history = append(a.history, msg)
	a.historyGen++
	a.histMu.Unlock()
}

// SetActiveTools stores the list of disabled tool names. buildToolList() uses
// this on every callOllama() call so tools added mid-conversation take effect immediately.
func (a *Agent) SetActiveTools(disabledNames []string) {
	a.disabledTools = disabledNames
}

// buildToolList assembles the full tool list for the current call, minus any
// disabled tools. Called on every Ollama request so dynamic tools (custom Python
// scripts, MCP tools) are always up-to-date without requiring a session restart.
func (a *Agent) buildToolList() []ollama.Tool {
	all, _ := a.buildToolListWithCachePrefix()
	return all
}

func (a *Agent) buildToolListWithCachePrefix() ([]ollama.Tool, int) {
	profile := a.promptProfile()
	native := nativeToolsFor(profile != "guided")
	if profile == "minimal" {
		native = minimalToolCatalog(native)
	}
	all := append(native, a.executor.AllDynamicTools()...)
	available := all[:0]
	nativeKept := 0
	seen := make(map[string]bool, len(all))
	for i, tool := range all {
		var allowed bool
		tool, allowed = a.executor.availableTool(tool)
		if !allowed {
			continue
		}
		if a.executor.hiddenTools[tool.Function.Name] {
			continue
		}
		if tool.Function.Name == "subagent" && a.executor.serverTools["subagent"] == nil {
			continue
		}
		// A script manually written in agent_tools/ can share its declared name
		// with the canonical file produced by register_tool. Anthropic rejects
		// duplicate tool names, so expose only the first dispatchable definition.
		if seen[tool.Function.Name] {
			continue
		}
		seen[tool.Function.Name] = true
		available = append(available, tool)
		if i < len(native) {
			nativeKept++
		}
	}
	all = available
	if len(a.disabledTools) == 0 {
		return all, nativeKept
	}
	disabled := make(map[string]bool, len(a.disabledTools))
	for _, n := range a.disabledTools {
		disabled[n] = true
	}
	filtered := make([]ollama.Tool, 0, len(all))
	nativeEnabled := 0
	for i, t := range all {
		if !disabled[t.Function.Name] {
			filtered = append(filtered, t)
			if i < nativeKept {
				nativeEnabled++
			}
		}
	}
	return filtered, nativeEnabled
}

// New creates a new Agent. personality is the editable system prompt section loaded
// from DB by the caller; pass "" to use the default.
func New(ollamaClient ollama.Backend, executor *ToolExecutor, model string, memStore *memory.Store, personality string) *Agent {
	a := &Agent{
		ollama:      ollamaClient,
		executor:    executor,
		model:       model,
		history:     []ollama.Message{},
		memStore:    memStore,
		sessionID:   defaultSessionID,
		personality: personality,
	}
	if memStore != nil {
		a.usageRecorder = memStore
	}
	a.loadProfile()
	return a
}

// SetUsageRecorder records model calls without enabling conversation persistence.
// A delegated agent uses the parent's recorder and task ID with scope "subagent".
func (a *Agent) SetUsageRecorder(recorder UsageRecorder, scope string) {
	a.usageRecorder = recorder
	a.usageScope = scope
}

// loadProfile loads the agent name and base personality for this session's
// owner. Sessions are user-namespaced ("u<id>-…"), so the identity keys live in
// that user's config scope — each user names and shapes their own agent.
// Un-prefixed sessions (legacy single-user, shared agents) read the global keys.
func (a *Agent) loadProfile() {
	a.basePersonality = ""
	a.agentName = ""
	a.limits = Limits{}
	a.location = time.Local
	if a.memStore == nil {
		return
	}
	store := a.memStore
	if m := userSessionPrefixRe.FindString(a.sessionID); m != "" && strings.HasPrefix(a.sessionID, m+"-") {
		store = store.ConfigScope(m)
	}
	ctx := context.Background()
	_, a.location = timeprefs.Read(ctx, store)
	if name, ok, err := store.GetConfig(ctx, memory.KeyAgentName); err == nil && ok {
		a.agentName = name
	}
	// The base persona is layered under every session (including the default one).
	if base, ok, err := store.GetConfig(ctx, memory.KeyPersonalityBase); err == nil && ok {
		a.basePersonality = base
	}
	// Turn budget — edited in Settings, so re-read per turn like the persona.
	if v, ok, err := store.GetConfig(ctx, memory.KeyAgentMaxIterations); err == nil && ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			a.limits.MaxIterations = ClampIterations(n)
		}
	}
	if v, ok, err := store.GetConfig(ctx, memory.KeyAgentThinking); err == nil && ok {
		if t := strings.TrimSpace(v); t != "" {
			on := t != "off" && t != "false" && t != "0"
			a.limits.Thinking = &on
		}
	}
	a.limits.PromptProfile, _, _ = store.GetConfig(ctx, memory.KeyAgentPromptProfile)
	if v, ok, err := store.GetConfig(ctx, memory.KeyAgentLeanPrompt); err == nil && ok {
		if t := strings.TrimSpace(v); t != "" {
			on := t == "on" || t == "true" || t == "1"
			a.limits.LeanPrompt = &on
		}
	}
	if v, ok, err := store.GetConfig(ctx, memory.KeyAgentReasoningEffort); err == nil && ok {
		a.limits.ReasoningEffort = NormalizeReasoningEffort(v)
	}
}

// ResetHistory clears in-memory history and, if a memory store is configured, the DB history too.
func (a *Agent) ResetHistory() error {
	a.histMu.Lock()
	defer a.histMu.Unlock()
	if a.memStore != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.memStore.ClearHistory(ctx, a.sessionID); err != nil {
			return fmt.Errorf("clear history: %w", err)
		}
	}
	a.forgetHistoryLocked()
	return nil
}

// ForgetHistory discards this agent's cached conversation after a reset from
// another client. It never writes the store, which may already contain new turns.
func (a *Agent) ForgetHistory() {
	a.histMu.Lock()
	defer a.histMu.Unlock()
	a.forgetHistoryLocked()
}

func (a *Agent) forgetHistoryLocked() {
	a.history = []ollama.Message{}
	a.pendingPersisted = nil
	a.toolSeq = 0
	a.historyLoaded = false
	a.historyGen++
}

// SetSession switches the agent to a different session, resetting in-memory state.
// Model returns the currently selected chat model (telemetry).
func (a *Agent) Model() string { return a.model }

func (a *Agent) SetSession(sessionID, personality string) {
	a.sessionID = sessionID
	a.personality = personality
	a.loadProfile()
	a.histMu.Lock()
	a.history = []ollama.Message{}
	a.pendingPersisted = nil
	a.toolSeq = 0
	a.historyLoaded = false
	a.historyGen++
	a.histMu.Unlock()
}

// clampHistoryTail trims a freshly loaded history tail down to maxRows, and
// reports whether anything was dropped.
//
// The cut never lands mid-turn: a "tool" row whose parent assistant tool_calls
// fell outside the window is a malformed sequence for the backends that
// validate the pairing, and an assistant reply without the question it answers
// is merely confusing. So the window is advanced to the first user row — the
// same boundary rule compactLiveContextTo cuts on. A window holding no user row
// at all is dropped entirely rather than replayed headless.
func clampHistoryTail(entries []memory.HistoryEntry, maxRows int) ([]memory.HistoryEntry, bool) {
	if maxRows <= 0 || len(entries) <= maxRows {
		return entries, false
	}
	entries = entries[len(entries)-maxRows:]
	cut := 0
	for cut < len(entries) && entries[cut].Role != "user" {
		cut++
	}
	return entries[cut:], true
}

// loadHistoryFromDB populates a.history from the DB on first call.
func (a *Agent) loadHistoryFromDB(ctx context.Context) {
	// Fetch the active span after the persisted summary, with a proportional
	// safety bound rather than truncating a 500k-token model to 200 rows.
	replayRows := historyReplayMaxMessages
	if os.Getenv("HISTORY_REPLAY_MAX_MESSAGES") == "" {
		if n := a.effectiveHistoryBudget() / 128; n > replayRows {
			replayRows = n
		}
		if replayRows > 20000 {
			replayRows = 20000
		}
	}
	a.histMu.Lock()
	defer a.histMu.Unlock()
	if a.historyLoaded || a.memStore == nil {
		a.historyLoaded = true
		return
	}
	a.historyLoaded = true

	// Read one row beyond the cap so a truncation is detectable, and only the
	// tail — the head of a long-running space's history can never fit the
	// model's context anyway. See historyReplayMaxMessages.
	maxRows := replayRows
	entries, err := a.memStore.LoadActiveHistoryTail(ctx, a.sessionID, maxRows+1)
	if err != nil {
		log.Printf("[agent] load history: %v", err)
		return
	}
	// A previous Agent on this session may have compacted its live context
	// (see compactLiveContextTo). Replay the same state instead of the raw
	// history: the note stands in for every row before BeforeID, so a page
	// reload or a new connection doesn't hand the model a different (and
	// possibly over-budget) context than the one it was just working with.
	lc := a.memStore.GetLiveCompaction(ctx, a.sessionID)
	if lc != nil {
		kept := entries[:0]
		for _, e := range entries {
			if e.ID >= lc.BeforeID {
				kept = append(kept, e)
			}
		}
		entries = kept
	}
	// Apply the cap to what's left once the compaction note has taken its share.
	entries, truncated := clampHistoryTail(entries, maxRows)
	if lc != nil {
		a.history = append(a.history, ollama.Message{Role: "user", Content: lc.Summary})
	}
	if truncated {
		a.history = append(a.history, ollama.Message{Role: "user", Content: historyTruncatedNote})
	}
	for _, e := range entries {
		content := e.Content
		if e.Role == "error" && !strings.HasPrefix(content, agentStopPrefix) {
			continue // Other UI diagnostics do not belong in the model prompt.
		}
		// Inject timestamp prefix on user messages only so the model can reason about time
		// (not on assistant messages, to avoid the model mimicking the pattern in its responses)
		if e.Role == "user" {
			content = a.timestampedUserContent(e.Content, e.CreatedAt)
		}
		msg := ollama.Message{Role: e.Role, Content: content, DBID: e.ID}
		if e.Role == "error" {
			msg.Role = "user" // Replay the recorded execution status as context.
		}
		if len(e.ToolCalls) > 0 && string(e.ToolCalls) != "null" {
			var tcs []ollama.ToolCall
			if json.Unmarshal(e.ToolCalls, &tcs) == nil {
				msg.ToolCalls = tcs
			}
		}
		if msg.Role == "assistant" {
			msg.ProviderBlocks = restoreProviderReplay(e.ProviderMetadata, msg.ToolCalls)
		}
		a.history = append(a.history, msg)
	}
	var unknownResults int
	a.history, unknownResults = normalizeReplayedToolBatches(a.history)
	if unknownResults > 0 {
		log.Printf("[agent] session=%s replay includes %d missing tool results with unknown outcomes; archive unchanged", a.sessionID, unknownResults)
	}
	switch {
	case lc != nil:
		log.Printf("[agent] session=%s loaded %d messages from DB (replayed live compaction note, rows before id %d covered by it, truncated=%v)", a.sessionID, len(a.history), lc.BeforeID, truncated)
	case truncated:
		log.Printf("[agent] session=%s loaded %d messages from DB (capped at the %d most recent rows)", a.sessionID, len(a.history), maxRows)
	default:
		log.Printf("[agent] session=%s loaded %d messages from DB", a.sessionID, len(a.history))
	}
}

// compactLiveContextIfNeeded shrinks the LIVE in-memory history when it gets
// critically large, independently of
// the immutable stored transcript. Never
// touches tool-result CONTENT — never truncates an MCP or any other tool's
// payload, only decides whether an older message is kept or replaced by a
// short summary of the span it was part of. Only ever cuts at a "user"
// message boundary so an in-progress turn's own tool calls are never split
// from the assistant message that requested them — this also means it can
// never discard the CURRENT task's own working data, only completed older
// turns.
// effectiveHistoryBudget reserves output and the measured system/tools payload,
// then sizes history from the selected model's effective context window.
func (a *Agent) modelInputBudgetChars() int {
	a.histMu.Lock()
	tokens, maxOutput, overhead, ratio := a.modelContextTokens, a.modelMaxOutputTokens, a.contextOverheadChars, a.contextCharsPerToken
	a.histMu.Unlock()
	if tokens <= 0 {
		return 0
	}
	if ratio <= 0 {
		ratio = 3.5
	}
	if overhead == 0 {
		overhead = int(10_000 * ratio)
	}
	return int(float64(tokens-modelOutputReserve(tokens, maxOutput))*ratio) - overhead
}

func (a *Agent) effectiveHistoryBudget() int {
	budget := liveContextCharBudget
	a.histMu.Lock()
	known := a.modelContextTokens > 0
	a.histMu.Unlock()
	if known {
		budget = a.modelInputBudgetChars()
		if budget < 1024 {
			budget = 1024
		}
		if os.Getenv("LIVE_CONTEXT_CHAR_BUDGET") != "" && liveContextCharBudget < budget {
			budget = liveContextCharBudget
		}
	} else if a.ollama != nil {
		if b := a.ollama.ContextBudgetChars(); b > 0 && b < budget {
			budget = b
		}
	}
	if b := a.limitsOverride.HistoryBudgetChars; b > 0 && b < budget {
		budget = b
	}
	return budget
}

func modelOutputReserve(tokens, maxOutput int) int {
	if maxOutput <= 0 {
		maxOutput = ollama.DefaultNumPredict
	}
	if tokens > 0 && tokens/4 < maxOutput {
		return tokens / 4
	}
	return maxOutput
}

func (a *Agent) refreshModelCapabilities(ctx context.Context) {
	var info ollama.ModelCapabilities
	if provider, ok := a.ollama.(ollama.CapabilitiesProvider); ok {
		info, _ = provider.ModelCapabilities(ctx, a.model)
	}
	a.histMu.Lock()
	a.modelContextTokens = info.ContextWindow
	a.modelMaxOutputTokens = info.MaxOutputTokens
	a.histMu.Unlock()
	if info.Vision != nil {
		a.SetChatBlind(!*info.Vision)
		a.executor.SetChatBlind(!*info.Vision)
		if !*info.Vision {
			a.stripHistoryImages()
		}
	}
}

func (a *Agent) compactLiveContextIfNeeded(ctx context.Context, events chan<- Event) {
	budget := a.effectiveHistoryBudget()
	if a.liveHistoryChars() > budget {
		a.compactLiveContextTo(ctx, events, int(float64(budget)*0.6))
	}
}

// liveHistoryChars is the total content size of the live history.
func (a *Agent) liveHistoryChars() int {
	a.histMu.Lock()
	defer a.histMu.Unlock()
	total := 0
	for _, m := range a.history {
		total += messageContextChars(m)
	}
	return total
}

// liveContextSoftRatio is the fraction of the effective budget past which a
// turn's end triggers a PROACTIVE compaction in the background (see
// compactLiveContextProactively), well before the hard budget forces one in
// the foreground at the start of a turn — where the user waits through the
// summarization call with nothing but a progress line.
const liveContextSoftRatio = 0.85

// needsProactiveCompaction reports whether the live history has crossed the
// soft threshold.
func (a *Agent) needsProactiveCompaction() bool {
	return a.liveHistoryChars() > int(float64(a.effectiveHistoryBudget())*liveContextSoftRatio)
}

// compactLiveContextProactively is deferred by every turn: once the turn is
// over and the live history sits above the soft threshold, it compacts in the
// background, off the user's critical path. No events channel — the turn's
// channel is closed by the time this runs — so the outcome is logged only; the
// note the pass leaves in the history is what tells the model what happened.
// Safe against the next turn starting meanwhile: compactLiveContextTo splices
// against the current history, and a foreground pass simply waits on compactMu
// then finds nothing left to cut.
func (a *Agent) compactLiveContextProactively() {
	if !a.needsProactiveCompaction() {
		return
	}
	go a.compactLiveContextTo(context.Background(), nil, int(float64(a.effectiveHistoryBudget())*0.6))
}

// forceCompactLiveContext compacts even when the live history is nominally under
// budget — the recovery path when a turn came back truncated (empty output at
// done_reason=length): shrink toward 60% of the effective budget to free
// generation room before retrying. A no-op when there's nothing older safe to
// drop (a single huge in-progress turn), in which case the caller surfaces the
// "start a new chat" notice.
func (a *Agent) forceCompactLiveContext(ctx context.Context, events chan<- Event) {
	a.compactLiveContextTo(ctx, events, int(float64(a.effectiveHistoryBudget())*0.6))
}

// compactLiveContextTo replaces the oldest completed turns with a summary until
// the kept tail is under `target` chars, cutting only at a safe "user" boundary.
// events may be nil (background pass): then nothing is announced to the UI.
func (a *Agent) compactLiveContextTo(ctx context.Context, events chan<- Event, target int) error {
	a.compactMu.Lock()
	defer a.compactMu.Unlock()

	a.histMu.Lock()
	total := 0
	for _, m := range a.history {
		total += messageContextChars(m)
	}
	// Walk forward from the start until the KEPT tail is back under the target,
	// then advance past any tool batch or reordered persisted message range.
	cut, kept := 0, total
	for cut < len(a.history) && kept > target {
		kept -= messageContextChars(a.history[cut])
		cut++
	}
	cut = safeCompactionCut(a.history, cut)
	if cut == 0 || cut >= len(a.history) {
		a.histMu.Unlock()
		return nil // nothing safe to drop (e.g. a single huge in-progress turn)
	}
	dropped := append([]ollama.Message(nil), a.history[:cut]...)
	genBefore := a.historyGen
	a.histMu.Unlock()

	summary, err := a.summarizeDroppedSpan(ctx, dropped)
	if err != nil {
		log.Printf("[agent] session=%s compaction failed; history retained: %v", a.sessionID, err)
		if events != nil {
			events <- Event{Type: "progress", Content: "Context summary failed; conversation retained. Retry when the provider is available."}
		}
		return err
	}

	a.histMu.Lock()
	if a.historyGen != genBefore {
		// An external history mutation ran while summarizeDroppedSpan was
		// in flight (deliberately unlocked, possibly for a couple of minutes) —
		// a.history has moved on since `dropped` was captured. Applying our
		// stale view now would silently discard whatever that concurrent call
		// did (a note, a "new chat", a session switch). Skip this pass; if
		// still over budget, the next check will recompute from the current
		// state.
		genNow := a.historyGen
		a.histMu.Unlock()
		log.Printf("[agent] session=%s compaction aborted: history changed concurrently (gen %d -> %d)", a.sessionID, genBefore, genNow)
		return errors.New("context changed while summarizing; retry")
	}
	note := "[Context compacted automatically — summary of the earlier exchanges: " + summary + "]"
	// Splice against the CURRENT history, not a tail captured before the
	// summarization call: this may be a background pass and the next turn may
	// already have appended its own messages after the cut. Only gen-bumping
	// mutations change what precedes the cut; plain appends never do, so
	// history[:cut] is still exactly the span that was summarized.
	tail := a.history[cut:]
	beforeID := minDBID(tail)
	if beforeID == 0 {
		if m := maxDBID(dropped); m > 0 {
			beforeID = m + 1
		}
	}
	a.history = append([]ollama.Message{{Role: "user", Content: note}}, tail...)
	a.historyGen++
	// Serialize persistence with ResetHistory, so an old background compaction
	// cannot be written back after the reset has cleared the database.
	a.persistLiveCompaction(note, beforeID)
	a.histMu.Unlock()

	log.Printf("[agent] session=%s compacted live context: dropped %d messages, kept %d (summary %d chars)", a.sessionID, len(dropped), len(tail), len(summary))
	if events != nil {
		events <- Event{Type: "progress", Content: fmt.Sprintf("Context compacted (%d older messages summarized) to stay within the model's limits.", len(dropped))}
	}

	return nil
}

// CompactContext lightens a dormant session without deleting its transcript.
// Callers must serialize it with turns on this session.
func (a *Agent) CompactContext(ctx context.Context) error {
	a.loadHistoryFromDB(ctx)
	a.mergePersistedMessages()
	return a.compactLiveContextTo(ctx, nil, a.liveHistoryChars()/2)
}

// minDBID returns the lowest row id in msgs (0 if none is persisted).
func minDBID(msgs []ollama.Message) int64 {
	var min int64
	for _, m := range msgs {
		if m.DBID > 0 && (min == 0 || m.DBID < min) {
			min = m.DBID
		}
	}
	return min
}

// maxDBID returns the highest row id among msgs (0 if none is persisted).
func maxDBID(msgs []ollama.Message) int64 {
	var max int64
	for _, m := range msgs {
		if m.DBID > max {
			max = m.DBID
		}
	}
	return max
}

// persistLiveCompaction records the compaction note and its boundary so a fresh
// Agent on this session replays the same context (see loadHistoryFromDB).
// Best-effort: a failure only means a reload falls back to the raw history.
func (a *Agent) persistLiveCompaction(note string, beforeID int64) {
	if a.memStore == nil || beforeID == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.memStore.AdvanceLiveCompaction(ctx, a.sessionID, memory.LiveCompaction{Summary: note, BeforeID: beforeID}); err != nil {
		log.Printf("[agent] session=%s persist live compaction: %v", a.sessionID, err)
	}
}

// Caps applied to each message when building the excerpt handed to the
// summarizer. Tool outputs are the bulk of a long session's history (file
// reads, HTTP bodies, search results) and the least useful to a summary —
// what matters is that the tool was called and what was concluded from it,
// which the assistant's own messages carry. Measured on Flash-Next: a raw
// 80k-char span is a ~40k-token cold prefill (~60s); trimmed, the same span is
// a few thousand tokens.
const (
	excerptToolChars = 500
	excerptMsgHead   = 3000
	excerptMsgTail   = 800
)

// compactionExcerpt renders the dropped span as a compact transcript for the
// summarizer.
func compactionExcerpt(dropped []ollama.Message) string {
	var sb strings.Builder
	for _, m := range dropped {
		content := m.Content
		if m.Role == "tool" {
			if len(content) > excerptToolChars {
				content = content[:excerptToolChars] + fmt.Sprintf(" …[tool output truncated, %d chars total]", len(m.Content))
			}
		} else if len(content) > excerptMsgHead+excerptMsgTail {
			content = content[:excerptMsgHead] + fmt.Sprintf(" …[%d chars truncated]… ", len(m.Content)-excerptMsgHead-excerptMsgTail) + content[len(content)-excerptMsgTail:]
		}
		if len(m.ToolCalls) > 0 {
			names := make([]string, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				names = append(names, tc.Function.Name)
			}
			content = strings.TrimSpace("(called tools: " + strings.Join(names, ", ") + ") " + content)
		}
		if content == "" {
			continue
		}
		fmt.Fprintf(&sb, "[%s] %s\n", m.Role, content)
	}
	return sb.String()
}

// summarizeTimeout sizes the summarizer's deadline to the excerpt: a fixed
// allowance for queueing and generation plus prefill time proportional to the
// input. Measured cold prefill on Flash-Next behind LiteLLM is ~0.7 ms/char
// (58s for 82k chars), so 1s per 1000 chars leaves margin; the previous fixed
// 20s deadline expired on every realistic span and the model never got a
// summary — only the fallback note.
func summarizeTimeout(excerptChars int) time.Duration {
	d := 30*time.Second + time.Duration(excerptChars/1000)*time.Second
	if d > 180*time.Second {
		d = 180 * time.Second
	}
	return d
}

// compactionSummaryPrompt asks for a HANDOFF, not a recap: what the assistant
// needs to pick the conversation back up as if nothing had been cut.
const compactionSummaryPrompt = `You are compacting the older part of a live conversation between a user and an AI assistant that uses tools. The original messages will be removed; write the handoff summary the assistant needs to continue seamlessly. Cover, in this order:
1. What the user is trying to achieve overall, and the task in progress right now (or the last one completed).
2. Requests or questions from the user that are still unanswered or pending.
3. Decisions taken, constraints, and preferences the user stated.
4. Files, paths, URLs, identifiers and key values that were read, created or modified, with their last known state.
5. Errors met and whether they were resolved.
Be factual and specific; keep names, paths and values verbatim. If the excerpt begins with an earlier compaction note, integrate it — it describes even older context. Write in the language the user writes in. Output only the summary: no preamble, no commentary, no markdown headings.`

// summarizeDroppedSpan asks the model to summarize a span of messages being
// dropped from the live context during compaction. Returns an error instead
// of a summary when the model could not produce one (timeout, backend error,
// empty output) so the caller can be honest about it — never blocks the turn
// past its sized deadline. Runs silently (no streamed "stream" events) so it
// never appears as if the assistant said something in the visible transcript.
func (a *Agent) summarizeDroppedSpan(ctx context.Context, dropped []ollama.Message) (string, error) {
	excerpt := compactionExcerpt(dropped)
	if excerpt == "" {
		return "", errors.New("nothing to summarize")
	}

	timeout := summarizeTimeout(len(excerpt))
	sctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	started := time.Now()

	req := ollama.ChatRequest{
		Model:                  a.model,
		TaskID:                 AuxiliaryTaskID(ctx, "compaction", started),
		CacheSystemPrefixBytes: len(compactionSummaryPrompt),
		Messages: []ollama.Message{
			{Role: "system", Content: compactionSummaryPrompt},
			{Role: "user", Content: excerpt},
		},
		NoThinking: true,
		Options:    ollama.Options{NumPredict: 1000},
	}
	var validationErr error
	completed := false
	result, firstErr := collectModelStream(sctx, a.ollama, req, func(ev ollama.StreamEvent) {
		if len(ev.ToolCalls) > 0 && validationErr == nil {
			validationErr = errors.New("summarization returned unexpected tool calls")
		}
		if ev.Done {
			switch ev.DoneReason {
			case "stop", "end_turn", "stop_sequence":
				completed = true
			default:
				if validationErr == nil {
					validationErr = fmt.Errorf("summarization did not finish successfully (%q)", ev.DoneReason)
				}
			}
		}
	})
	a.recordAuxiliaryModelUsage(ctx, req, "compaction", started, result.Usage, result.Complete && firstErr == nil)
	if validationErr != nil {
		firstErr = validationErr
	}
	if firstErr == nil {
		firstErr = sctx.Err()
	}
	if firstErr != nil {
		if errors.Is(sctx.Err(), context.Canceled) {
			return "", fmt.Errorf("summarization cancelled: %w", sctx.Err())
		}
		if errors.Is(sctx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("summarization timed out after %s (excerpt %d chars)", timeout, len(excerpt))
		}
		return "", fmt.Errorf("summarization failed after %s: %w", time.Since(started).Round(time.Second), firstErr)
	}
	if !completed {
		return "", errors.New("summarization ended without a successful terminal event")
	}
	summary := strings.TrimSpace(stripThinkingBlocks(result.Content))
	if summary == "" {
		return "", errors.New("model returned an empty summary")
	}
	return summary, nil
}

// stripThinkingBlocks removes <thought>…</thought> and <thinking>…</thinking> blocks
// that some models include in their output as internal reasoning.
func stripThinkingBlocks(s string) string {
	for _, tag := range []string{"thought", "thinking", "think"} {
		open, close := "<"+tag+">", "</"+tag+">"
		for {
			start := strings.Index(strings.ToLower(s), open)
			if start == -1 {
				break
			}
			end := strings.Index(strings.ToLower(s[start:]), close)
			if end == -1 {
				// Unclosed tag: remove just the opening tag and keep the rest,
				// so the visible response is not silently lost.
				s = s[:start] + s[start+len(open):]
				break
			}
			s = s[:start] + s[start+end+len(close):]
		}
	}
	return strings.TrimSpace(s)
}

// Announce-without-acting guard. Measured on qwen3.8 (session model-test,
// 2026-08-20): the model ends a response on a stated next step ("je corrige
// l'outil", "je crée le widget") with zero tool calls, expecting a further
// turn — but a no-tool-call response ends the turn, so the task dies on a
// promise. systemPromptActTurn forbids it; this nudge is the harness-side
// fallback, gated on the reply *ending* with first-person intent so turns
// that close on a genuine report pay nothing.
const maxIntentNudges = 1

const intentNudgeMsg = "Execution reminder: a reply without tool calls ends this turn. If you need clarification, authorization, or have already answered the request, stop and give that answer or question. Only if the user already requested an action and you have what you need, perform it with the relevant tool instead of merely announcing it."

// announceTailRe matches first-person intent phrasings ("je corrige…", "I'll…")
// in the tail of a reply. French first (the fleet's working language), then
// English. Deliberately conservative: past-tense reports ("je viens de créer",
// "widget created") must not match.
var announceTailRe = regexp.MustCompile(`(?i)\b(je (vais|m'en occupe|m'y mets|m'attaque|continue|commence|reprends|relance|relis|lis|corrige|crée|génère|lance|passe|termine|finis|fais|remets|resserre|répare|modifie|change|déploie|installe|configure|vérifie|teste|récupère|télécharge|écris|prépare|construis|patche?)|j['’](écris|ecris)|on (va|s'y met)|maintenant je|i('ll| will| am going to|'m going to)|let me|now i|next i)\b`)

// Never override a question or an explicit wait, including a clarification
// phrased without a question mark. All prompt profiles can announce work
// without calling a tool; the harness must handle that consistently.
var waitingForUserRe = regexp.MustCompile(`(?i)(\b(wait|waiting|await|awaiting|until|unless|clarif|confirm|which|whether|please (provide|specify|choose|tell)|let me know|need (you|your))|j.attends|en attente|avant de|besoin de|précis|precis|confirme|dis.moi|dites.moi|indique|quel(le|s|les)?\b|si tu|si vous|une fois)`)

func shouldNudgeAnnouncement(response string) bool {
	visible := stripThinkingBlocks(response)
	if strings.ContainsAny(visible, "?？") || waitingForUserRe.MatchString(visible) {
		return false
	}
	return announceTailRe.MatchString(replyTail(visible))
}

// replyTail returns the last 200 runes of a reply — enough to hold the closing
// sentence or two where the announcement pattern shows up, without letting an
// intent phrase quoted early in a long final report trigger the nudge.
func replyTail(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > 200 {
		r = r[len(r)-200:]
	}
	return string(r)
}

// sanitizeForDB makes a string safe for Postgres TEXT columns: replaces
// invalid UTF-8 sequences (e.g. raw gzip bytes leaked into a tool result)
// and strips NUL bytes, both of which Postgres rejects at insert time.
func sanitizeForDB(s string) string {
	if utf8.ValidString(s) && !strings.ContainsRune(s, 0) {
		return s
	}
	s = strings.ToValidUTF8(s, "�")
	return strings.ReplaceAll(s, "\x00", "")
}

// saveMessageToDB persists a single message to the DB (best-effort) and
// returns its row id (0 when not persisted).
func (a *Agent) saveMessageToDB(ctx context.Context, msg ollama.Message) int64 {
	if a.memStore == nil {
		return 0
	}
	var toolCallsJSON json.RawMessage
	if len(msg.ToolCalls) > 0 {
		b, _ := json.Marshal(redactedToolCalls(msg.ToolCalls))
		toolCallsJSON = b
	}
	id, err := a.memStore.AppendMessageWithProviderMetadata(ctx, a.sessionID, msg.Role, sanitizeForDB(msg.Content), toolCallsJSON, providerReplayMetadata(msg))
	if err != nil {
		log.Printf("[agent] save message: %v", err)
		return 0
	}
	return id
}

// Once an assistant tool batch is accepted, record every result even if Stop
// cancels the task. Without those rows a reload could replay unanswered calls.
func (a *Agent) saveToolBatchMessageToDB(ctx context.Context, msg ollama.Message) int64 {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	return a.saveMessageToDB(saveCtx, msg)
}

// Personal timezone is reloaded each turn; TZ remains the deployment fallback.
func (a *Agent) timeLocation() *time.Location {
	if a.location != nil {
		return a.location
	}
	return time.Local
}

// Keep the request time in the conversation, not the system prompt: appending a
// new user turn preserves Anthropic's cached prefix from previous turns.
func (a *Agent) timestampedUserContent(content string, at time.Time) string {
	return fmt.Sprintf("[%s (%s)] %s",
		at.In(a.timeLocation()).Format("2006-01-02 Monday 15:04:05 MST -07:00"),
		a.timeLocation().String(), content)
}

// buildSystemPrompt assembles the full system prompt for the current request.
// learningsCtx is a pre-fetched snippet from the agent-learnings RAG (may be empty).
func (a *Agent) buildSystemPrompt(ctx context.Context, learningsCtx string) string {
	prompt, _ := a.buildSystemPromptWithCachePrefix(ctx, learningsCtx)
	return prompt
}

func (a *Agent) buildSystemPromptWithCachePrefix(ctx context.Context, learningsCtx string) (string, int) {
	var sb strings.Builder
	// Layered personality: base (default) + this session's own adaptation.
	persona := a.basePersonality
	if a.personality != "" {
		if persona != "" {
			persona += "\n\n# Workspace-specific adaptation\n"
		}
		persona += a.personality
	}

	if a.channel == voiceChannel {
		return a.buildVoiceSystemPrompt(ctx, learningsCtx, persona)
	}

	profile := a.promptProfile()
	prefix := a.cachedSystemPromptPrefix(systemPromptPrefixKey{
		name: a.agentName, persona: persona, profile: profile,
	})
	sb.Grow(len(prefix) + 1024)
	sb.WriteString(prefix)
	lean := profile != "guided"
	minimal := profile == "minimal"
	cachePrefixBytes := len(prefix)

	// Channel guidance: the "telegram" session is the user texting from their phone.
	if a.sessionID == telegramSessionID {
		sb.WriteString("\n\n## Channel: Telegram\nYou are texting the user on Telegram (their phone), not the dashboard. Reply like a text message: short and conversational, usually one or two sentences, no headings or long recaps. A simple \"thanks\" just needs a brief \"you're welcome\" — do not re-check state, recap, or re-run any task. Only perform actions or use tools when the user clearly asks for something new in their latest message; otherwise just reply in words.")
	}

	// Inject conversation summary if any
	if a.memStore != nil {
		if summary := a.memStore.GetSummary(ctx, a.sessionID); summary != "" {
			sb.WriteString("\n\n## Context from previous conversation\n\n")
			sb.WriteString(summary)
		}
	}

	// Inject user profile (always full — small and universally relevant)
	if a.userProfileFn != nil {
		if profile := a.userProfileFn(); profile != "" {
			sb.WriteString("\n\n## User profile\n\n")
			sb.WriteString(profile)
		}
	}

	// Inject relevant past learnings from the agent-learnings RAG
	if learningsCtx != "" {
		sb.WriteString("\n\n## Lessons from past experience\n\n")
		sb.WriteString(learningsCtx)
	}

	// Inject RAG context
	if a.ragCtxFn != nil {
		if extra := a.ragCtxFn(); extra != "" {
			sb.WriteString("\n\n")
			sb.WriteString(extra)
		}
	}

	// Inject MCP server context
	if a.mcpCtxFn != nil {
		if extra := a.mcpCtxFn(); extra != "" {
			sb.WriteString("\n\n")
			sb.WriteString(extra)
		}
	}

	// Inject saved-skills index
	if a.skillsCtxFn != nil {
		if extra := a.skillsCtxFn(); extra != "" {
			sb.WriteString("\n\n")
			sb.WriteString(extra)
		}
	}

	// Inject the live index of services the agent has deployed.
	if !minimal && a.servicesCtxFn != nil {
		if extra := a.servicesCtxFn(); extra != "" {
			sb.WriteString("\n\n")
			sb.WriteString(extra)
		}
	}

	// Inject what the user is currently looking at (context-aware chat).
	if a.viewCtxFn != nil {
		if v := a.viewCtxFn(); v != "" {
			sb.WriteString("\n\n## What the user is looking at right now\n")
			sb.WriteString(v)
			sb.WriteString("\nWhen the user says \"this\", \"it\", \"this email/note/event/task\", assume they mean what they are looking at above; act on it directly using the ids given (no need to ask which one).")
			sb.WriteString("\nYou are the glue between the apps: freely turn one thing into another when asked — an email into a task or calendar event, a task or note into a dashboard widget, etc. Use the relevant tools in sequence (e.g. read the email by UID, then create the task). When it's clearly useful, briefly offer such a bridge yourself (\"Want me to add this to your calendar?\"), but don't act without being asked.")
		}
	}

	// Global assistant: overview of every workspace (super-agent tier).
	if a.globalCtxFn != nil {
		if v := a.globalCtxFn(); v != "" {
			sb.WriteString("\n\n## You are the global assistant\n")
			sb.WriteString("You see and act across the user's entire space — all workspaces, plus mail, calendar, notes and tasks. The user's workspaces:\n")
			sb.WriteString(v)
		}
	}

	// The user's local request time lives in the latest user message. Recomputing
	// it here on every model call would invalidate the cached conversation prefix
	// whenever the minute changes during a long tool loop.
	fmt.Fprintf(&sb, "\n\nUser messages begin with their local request timestamp and timezone. The latest timestamp is the time of the request, not a live clock; use an available tool if the exact current time matters later. Never repeat these internal timestamps in your responses. Current session ID: `%s`. Wherever these instructions say SESSION_ID, use this exact string. Widget tool calls use prismTool(name,args), which handles session/auth automatically; do not append a session parameter to that helper.", a.sessionID)

	// Grounding rule, near the end on purpose: late-prompt instructions are the
	// ones this size of model actually follows (see systemPromptRole's measurements).
	if !minimal {
		sb.WriteString(systemPromptGrounding)
	}
	// The dashboard delivery contract applies equally to every prompt profile.
	sb.WriteString(systemPromptDeliverable)
	if !minimal {
		if lean {
			// A capable model over-delivers; the small-model act-turn crutch is
			// replaced by the harness fact it cannot guess (a reply without a tool
			// call ends the turn) and by the opposite discipline.
			sb.WriteString(systemPromptTurnContract)
			sb.WriteString(systemPromptKeepItSimple)
		} else {
			sb.WriteString(systemPromptActTurn)
		}

	}

	return sb.String(), cachePrefixBytes
}

// Chat processes a user message (with optional images) and streams events.
// images is a slice of base64-encoded image strings (raw base64, no data-URL prefix).
func (a *Agent) Chat(ctx context.Context, userMsg string, images []string, events chan<- Event) {
	// Snapshot the workspace into git once this turn ends, on every exit path.
	// Fire-and-forget on a background context so a cancelled/disconnected request
	// still commits, and so it never adds latency to the reply. CommitWorkspace is
	// serialized and fail-safe — it can never break the turn.
	defer func() { go a.executor.CommitWorkspace(context.Background(), userMsg) }()
	// Once this turn is over, compact the live context in the background if it
	// has grown past the soft threshold — so the NEXT turn doesn't start with a
	// forced foreground compaction the user has to sit through.
	defer a.compactLiveContextProactively()

	// Re-read the agent's name and base persona once per turn. They live in the DB and
	// are edited in Settings while this agent is connected, so loading them only at
	// construction made an edit invisible until the page was reloaded — and "new chat"
	// doesn't help: it clears the history but keeps the same Agent. Two small SELECTs
	// against an LLM call is free.
	a.loadProfile()

	// Load history from DB on first call in this session
	a.refreshModelCapabilities(ctx)
	a.loadHistoryFromDB(ctx)

	// Text-only OpenAI-compatible models reject image parts with a hard 400. Keep
	// the turn usable: the user message remains in the conversation, but the
	// model receives a clear notice that it cannot inspect the attachment.
	if a.chatBlind && len(images) > 0 {
		userMsg += fmt.Sprintf("\n[The user attached %d image(s), but this chat model cannot inspect images.]", len(images))
		images = nil
	}

	// Prefix user message with its local request time so the model can reason about time.
	// Only user messages get the prefix — assistant messages don't, to avoid the model
	// mimicking the pattern and outputting timestamps in its own responses.
	timestampedContent := a.timestampedUserContent(userMsg, time.Now())
	userMessage := ollama.Message{Role: "user", Content: timestampedContent, Images: images}

	// For DB: store clean content (created_at column is the canonical timestamp).
	// Saved before the in-memory append so the live copy carries its row id.
	dbContent := userMsg
	if len(images) > 0 {
		dbContent += fmt.Sprintf(" [%d image(s) attached]", len(images))
	}
	if id, _ := ctx.Value(receivedMessageKey{}).(int64); id > 0 {
		userMessage.DBID = id
		a.histMu.Lock()
		kept := a.history[:0]
		for _, previous := range a.history {
			if previous.DBID != id {
				kept = append(kept, previous)
			}
		}
		a.history = kept
		a.histMu.Unlock()
	} else {
		userMessage.DBID = a.saveMessageToDB(ctx, ollama.Message{Role: "user", Content: dbContent})
	}
	// The user-message row is a unique, content-free task ID. Child agents share
	// it via context; tests without a DB still get a per-turn fallback.
	taskID := fmt.Sprintf("%d", userMessage.DBID)
	if userMessage.DBID == 0 {
		taskID = fmt.Sprintf("local-%d", time.Now().UnixNano())
	}
	ctx = withTaskID(ctx, taskID)
	ctx = withAuxiliaryUsage(ctx, a.usageRecorder, a.sessionID, a.promptProfile())
	a.histMu.Lock()
	a.history = append(a.history, userMessage)
	historyLen := len(a.history)
	a.histMu.Unlock()

	// Fetch relevant past learnings once per turn (before the tool loop).
	// Use a short timeout so a slow embed model doesn't block the whole turn.
	var learningsCtx string
	if a.learningsCtxFn != nil {
		lctx, lcancel := context.WithTimeout(ctx, 10*time.Second)
		learningsCtx = a.learningsCtxFn(lctx, userMsg)
		lcancel()
	}

	log.Printf("[agent] session=%s model=%q backend=%T calling model with %d history messages", a.sessionID, a.model, a.ollama, historyLen)

	var toolLoops toolLoopDetector

	// Resolved once per turn: a Settings change lands on the next message,
	// never mid-turn.
	maxIterations, thinking := a.effectiveLimits()
	ctx = withModelBudget(ctx, maxIterations)
	ctx = withClaudeCatalog(ctx, a.model, a.ollama)
	a.turnThinking = thinking
	a.turnReasoningEffort = a.reasoningEffort()

	var emptyRetried bool
	intentNudges := 0
	intentNudgePending := false
	visionRetry := false
	// True once the user rejected a tool call this turn. The model then ends its
	// reply on "what would you like instead?" — which the intent-nudge heuristic
	// reads as an unfulfilled announcement and would push it to retry the very
	// call that was just rejected (measured on the first live test). A turn with
	// a rejection is allowed to end on a question.
	toolRejected := false
	for iter := 0; iter < maxIterations; iter++ {
		select {
		case <-ctx.Done():
			return
		default:
		}

		// Checked every iteration, not just at turn-end, so it also catches
		// bloat accumulating within one long multi-tool-call turn.
		a.compactLiveContextIfNeeded(ctx, events)

		fullContent, toolCalls, providerBlocks, doneReason, err := a.callOllamaWithReminder(ctx, learningsCtx, events, intentNudgePending)
		intentNudgePending = false
		if ctx.Err() != nil {
			a.keepPartialAssistant(ctx, fullContent)
			events <- Event{Type: "stream_end"}
			return
		}
		if err != nil {
			// Some compatible gateways advertise no vision capability only when
			// they receive the first image. Recover once by replaying the request
			// without image parts and remember the capability for later turns.
			if !visionRetry && isVisionUnsupportedError(err) {
				visionRetry = true
				a.SetChatBlind(true)
				a.stripHistoryImages()
				log.Printf("[agent] chat backend rejected images; retrying without image parts: %v", err)
				continue
			}
			// Keep only the text already received. A failed stream never authorizes
			// any tool calls accumulated before the failure.
			a.keepPartialAssistant(ctx, fullContent)
			if !errors.Is(err, context.Canceled) {
				events <- Event{Type: "error", Content: err.Error()}
			}
			events <- Event{Type: "stream_end"}
			return
		}

		// Keep partial text, but never execute an incomplete tool batch or report
		// a truncated generation as a completed task.
		if doneReason == "interrupted" || (isTruncation(doneReason) && (strings.TrimSpace(fullContent) != "" || len(toolCalls) > 0)) {
			a.keepPartialAssistant(ctx, fullContent)
			message := "The model connection ended before the response was complete. The partial reply was kept. Review it before asking to continue."
			if isTruncation(doneReason) {
				message = "The model reached its generation limit before finishing the response. The partial reply was kept. Review it before asking to continue."
			}
			events <- Event{Type: "error", Content: message}
			events <- Event{Type: "stream_end"}
			return
		}

		// Empty response: nothing usable came back. WHY it's empty decides the fix.
		if strings.TrimSpace(fullContent) == "" && len(toolCalls) == 0 && !(doneReason == "pause_turn" && len(providerBlocks) > 0) {
			// Truncation (done_reason=length/max_tokens): the model was cut off at
			// the token cap with nothing to show. TWO very different causes, told
			// apart by how big the live context actually is:
			//   - context genuinely huge → the prompt crowds out generation room →
			//     compacting frees room, and "start a new chat" is honest advice.
			//   - context small → the model spent its whole generation budget in
			//     the reasoning channel and never answered (heavy reasoner). This
			//     is NOT a context problem; compacting/new-chat won't help — the
			//     lever is capping reasoning_effort (see openai.reasoningEffort).
			// Reporting "context too long" when it's 6k tokens is a false diagnosis.
			if isTruncation(doneReason) {
				a.histMu.Lock()
				histChars := 0
				for _, m := range a.history {
					histChars += messageContextChars(m)
				}
				a.histMu.Unlock()
				contextBound := histChars > a.effectiveHistoryBudget()/2
				if !emptyRetried {
					log.Printf("[agent] truncated empty response (done_reason=%q, hist=%dc, context-bound=%v) — retrying", doneReason, histChars, contextBound)
					emptyRetried = true
					if contextBound {
						a.forceCompactLiveContext(ctx, events)
					}
					continue
				}
				log.Printf("[agent] truncated empty response again — stopping (context-bound=%v)", contextBound)
				msg := "The model exhausted its generation budget without producing a response. Try a shorter request or a lower reasoning effort."
				if contextBound {
					msg = "The model exhausted its generation budget without producing a response. The conversation context may be too large; compact it before continuing."
				}
				events <- Event{Type: "error", Content: msg}
				events <- Event{Type: "stream_end"}
				return
			}
			// Genuine empty (clean stop with no content): the model chose silence.
			// A single "continue" nudge is the right prod here.
			if !emptyRetried {
				log.Printf("[agent] empty response from model — retrying with 'continue'")
				emptyRetried = true
				a.histMu.Lock()
				a.history = append(a.history, ollama.Message{Role: "user", Content: "continue"})
				a.histMu.Unlock()
				continue
			}
			log.Printf("[agent] empty response from model again after retry — stopping")
			events <- Event{Type: "error", Content: "The model returned an empty response twice. Please retry or check the model settings."}
			events <- Event{Type: "stream_end"}
			return
		}
		emptyRetried = false

		// Store assistant turn with its tool_calls (proper Ollama tool-use format)
		assistantMsg := ollama.Message{
			Role:           "assistant",
			Content:        fullContent,
			ToolCalls:      toolCalls,
			ProviderBlocks: providerBlocks,
		}
		// Strip thinking blocks before saving to DB (not user-visible content)
		dbMsg := assistantMsg
		dbMsg.Content = stripThinkingBlocks(fullContent)
		if len(toolCalls) > 0 {
			assistantMsg.DBID = a.saveToolBatchMessageToDB(ctx, dbMsg)
		} else {
			assistantMsg.DBID = a.saveMessageToDB(ctx, dbMsg)
		}
		a.histMu.Lock()
		a.history = append(a.history, assistantMsg)
		a.histMu.Unlock()

		if doneReason == "pause_turn" && len(toolCalls) == 0 {
			continue // Anthropic's server-side tool search needs a resume request.
		}
		if len(toolCalls) == 0 {
			// Reply ends on an announced action with nothing to run it: nudge
			// the model to act instead of ending the turn (see announceTailRe).
			if !toolRejected && intentNudges < maxIntentNudges && shouldNudgeAnnouncement(fullContent) {
				intentNudges++
				log.Printf("[agent] reply ends on an announcement with no tool calls — nudging to act (%d/%d)", intentNudges, maxIntentNudges)
				// Keep the reminder only in the next request's leading system message.
				intentNudgePending = true
				continue
			}
			events <- Event{Type: "stream_end"}
			return
		}

		// Execute tools; each result becomes a "tool" message in history
		endVoiceTurn := false
		var loopError string
		for _, tc := range toolCalls {
			// Some backends leak template markers into the function name (measured:
			// gpt-oss harmony via vLLM's openai parser emits "widget<|channel|>commentary").
			// The pollution is deterministic, so without this the model retries the
			// same unknown tool until the loop detector kills the turn.
			if i := strings.Index(tc.Function.Name, "<|"); i >= 0 {
				tc.Function.Name = strings.TrimSpace(tc.Function.Name[:i])
			}
			a.histMu.Lock()
			a.toolSeq++
			// A recreated agent starts a fresh sequence while earlier tool blocks
			// may still be visible. A sequence-only ID could update an old block
			// and leave the new one "Running…".
			// The turn ID (saved user-message ID, or a local fallback) is
			// different for each turn and already available here.
			toolID := fmt.Sprintf("tool_%s_%d", taskID, a.toolSeq)
			a.histMu.Unlock()

			events <- Event{
				Type:  "tool_use",
				ID:    toolID,
				Tool:  tc.Function.Name,
				Input: redactToolArgs(tc.Function.Arguments),
			}

			var result string
			var toolImages []string
			toolFailed := false
			rejected := false
			// Manual approval gate. Voice bypasses it — a caller can't click, and
			// silence while the dashboard waits would read as a dead line.
			if ctx.Err() == nil && loopError == "" && tc.Function.ArgumentError == "" && a.channel != voiceChannel && a.approvalNeededFn != nil && a.approvalNeededFn() && a.awaitApprovalFn != nil {
				if a.prepareApprovalFn != nil {
					a.prepareApprovalFn(toolID)
				}
				events <- Event{Type: "approval_request", ID: toolID, Tool: tc.Function.Name, Input: tc.Function.Arguments}
				rejected = !a.awaitApprovalFn(ctx, toolID)
			}
			if ctx.Err() != nil {
				result = "Tool call cancelled before execution; no action was taken."
				toolFailed = true
			} else if loopError != "" {
				result = "Tool call skipped because repeated calls returned unchanged results. Review the previous results before continuing."
				toolFailed = true
			} else if tc.Function.ArgumentError != "" {
				result = "Error: " + tc.Function.ArgumentError
				toolFailed = true
			} else if rejected {
				toolRejected = true
				result = "Tool call rejected by the user. Do not retry it as-is — ask what they want done differently."
				toolFailed = true
			} else if tc.Function.Name == "tool_catalog" && catalogFromContext(ctx) != nil {
				if err := a.executor.Authorize(tc.Function.Name, tc.Function.Arguments); err != nil {
					result = fmt.Sprintf("Error: %v", err)
					toolFailed = true
				} else if ctx.Err() != nil {
					result = "Tool call cancelled before execution; no action was taken."
					toolFailed = true
				} else {
					var execErr error
					available, _ := a.buildToolListWithCachePrefix()
					result, execErr = catalogFromContext(ctx).execute(tc.Function.Arguments, available)
					if execErr != nil {
						result = fmt.Sprintf("Error: %v", execErr)
						toolFailed = true
					}
				}
			} else if tc.Function.Name == "update_system_prompt" {
				// Route the special-cased tool through the same policy checks as
				// every other tool, or a group with update_system_prompt disabled
				// (or a Webex sender without it) could still call it.
				if err := a.executor.Authorize(tc.Function.Name, tc.Function.Arguments); err != nil {
					result = fmt.Sprintf("Error: %v", err)
					toolFailed = true
				} else if ctx.Err() != nil {
					result = "Tool call cancelled before execution; no action was taken."
					toolFailed = true
				} else {
					result = a.handleUpdateSystemPrompt(ctx, tc.Function.Arguments)
				}
			} else {
				var execErr error
				result, toolImages, execErr = a.executor.Execute(ctx, tc.Function.Name, tc.Function.Arguments)
				if execErr != nil {
					if result == "" {
						result = fmt.Sprintf("Error: %v", execErr)
					} else {
						result = fmt.Sprintf("Error: %v\nOutput: %s", execErr, result)
					}
					toolFailed = true
				}
				a.emitToolSideEffects(tc.Function.Name, tc.Function.Arguments, events)
			}

			if a.channel == voiceChannel && tc.Function.Name == "end_call" && !toolFailed {
				endVoiceTurn = true
			}

			// Response attachments already have an immutable download/preview URL.
			// Keep their pixels for model vision without duplicating them in the
			// browser's tool-result and attachment replay events.
			var imageURLs []string
			if tc.Function.Name != "add_attachment" && len(toolImages) > 0 {
				var previewErr error
				imageURLs, previewErr = a.executor.toolImagePreviewURLs(toolImages)
				if previewErr != nil {
					log.Printf("[agent] could not save tool image previews: %v", previewErr)
				}
			}
			events <- Event{
				Type:      "tool_result",
				ID:        toolID,
				Output:    result,
				ImageURLs: imageURLs,
				IsError:   toolFailed,
			}
			if tc.Function.Name == "add_attachment" && !toolFailed {
				var attached struct {
					Attachment struct {
						Name string `json:"name"`
						URL  string `json:"url"`
					} `json:"attachment"`
				}
				if json.Unmarshal([]byte(result), &attached) == nil && attached.Attachment.URL != "" {
					events <- Event{Type: "attachment", Path: attached.Attachment.URL, Title: attached.Attachment.Name}
				}
			}

			toolMsg := ollama.Message{Role: "tool", Content: result}
			if tc.Function.Name == "browser_act" {
				toolMsg.Images = extractScreenshotImages(result, a.executor.WorkspaceDir())
			} else if len(toolImages) > 0 {
				toolMsg.Images = toolImages
			}
			if a.chatBlind && len(toolMsg.Images) > 0 {
				toolMsg.Content += "\n[This tool returned an image, but the selected chat model is configured without vision and cannot inspect it.]"
				toolMsg.Images = nil
			}
			toolMsg.DBID = a.saveToolBatchMessageToDB(ctx, toolMsg)
			a.histMu.Lock()
			a.history = append(a.history, toolMsg)
			if len(toolMsg.Images) > 0 {
				pruneSupersededDesktopScreenshots(a.history)
			}
			a.histMu.Unlock()
			if loopError == "" && toolLoops.observe(tc, result, toolMsg.Images) == toolLoopStop {
				loopError = fmt.Sprintf(
					"Loop detected: tool %q repeated unchanged results after a warning. Review the results or change the approach before continuing.",
					tc.Function.Name,
				)
			}
		}
		if ctx.Err() != nil {
			events <- Event{Type: "stream_end"}
			return
		}
		if loopError != "" {
			a.recordAgentStop(ctx, loopError)
			log.Printf("[agent] session=%s model=%q stopped: %s", a.sessionID, a.model, loopError)
			events <- Event{Type: "error", Content: loopError}
			events <- Event{Type: "stream_end"}
			return
		}
		if note := toolLoops.warning(); note != "" {
			a.histMu.Lock()
			a.history = append(a.history, ollama.Message{Role: "user", Content: note})
			a.histMu.Unlock()
			toolLoops.afterBatch()
		}
		if endVoiceTurn {
			// Vox drains the spoken farewell before hanging up. Finish the whole
			// tool batch, but do not ask the model for another post-hangup reply.
			events <- Event{Type: "stream_end"}
			return
		}
	}

	// Record the execution limit for the next turn as well as the UI.
	message := fmt.Sprintf("Iteration limit reached (%d model calls this turn). Review the last tool results or send a follow-up to continue.", maxIterations)
	a.recordAgentStop(ctx, message)
	events <- Event{Type: "error", Content: message}
	events <- Event{Type: "stream_end"}
}

// keepPartialAssistant preserves text received before interruption without
// replaying a tool batch that never completed. A cancelled request still needs
// a short independent window to save what the user already saw.
func (a *Agent) keepPartialAssistant(ctx context.Context, content string) {
	if strings.TrimSpace(content) == "" {
		return
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	partial := ollama.Message{Role: "assistant", Content: content}
	partial.DBID = a.saveMessageToDB(saveCtx, ollama.Message{Role: "assistant", Content: stripThinkingBlocks(content)})
	a.histMu.Lock()
	a.history = append(a.history, partial)
	a.histMu.Unlock()
}

// extractScreenshotImages parses a browser_act JSON result, reads any screenshot
// files, and returns them as base64-encoded strings for multimodal models.
func extractScreenshotImages(result, workspaceDir string) []string {
	var actions []struct {
		Action string `json:"action"`
		Status string `json:"status"`
		URL    string `json:"url"`
	}
	if err := json.Unmarshal([]byte(result), &actions); err != nil {
		return nil
	}
	var images []string
	for _, a := range actions {
		if a.Action != "screenshot" || a.Status != "ok" || a.URL == "" {
			continue
		}
		fname := strings.TrimPrefix(a.URL, "/screenshots/")
		data, err := workspace.ReadFile(workspaceDir, filepath.Join(".screenshots", fname))
		if err != nil {
			continue
		}
		images = append(images, base64.StdEncoding.EncodeToString(data))
	}
	return images
}

// extractScreenshotPaths returns the on-disk paths of the screenshots referenced
// in a browser_act result, so a vision captioner can describe them for a
// text-only chat model.
func extractScreenshotPaths(result, workspaceDir string) []string {
	var actions []struct {
		Action string `json:"action"`
		Status string `json:"status"`
		URL    string `json:"url"`
	}
	if err := json.Unmarshal([]byte(result), &actions); err != nil {
		return nil
	}
	var paths []string
	for _, a := range actions {
		if a.Action != "screenshot" || a.Status != "ok" || a.URL == "" {
			continue
		}
		fname := strings.TrimPrefix(a.URL, "/screenshots/")
		paths = append(paths, filepath.Join(workspaceDir, ".screenshots", fname))
	}
	return paths
}

// handleUpdateSystemPrompt processes the update_system_prompt tool call.
func (a *Agent) handleUpdateSystemPrompt(ctx context.Context, rawArgs json.RawMessage) string {
	var args struct {
		Personality string `json:"personality"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || args.Personality == "" {
		return "Error: personality field is required"
	}
	a.personality = args.Personality
	if a.memStore != nil {
		if err := a.memStore.SetConfig(ctx, memory.KeyPersonality+"_"+a.sessionID, args.Personality); err != nil {
			log.Printf("[agent] save personality: %v", err)
			return "System prompt updated in memory (DB save failed: " + err.Error() + ")"
		}
	}
	return "System prompt personality updated successfully. Changes take effect on the next message."
}

// stripHistoryImages removes image payloads after a backend proves it is text-only.
// Keep a short marker so the model knows an attachment existed and can ask the
// user for a description instead of hallucinating what it contained.
func (a *Agent) stripHistoryImages() {
	a.histMu.Lock()
	defer a.histMu.Unlock()
	for i := range a.history {
		if len(a.history[i].Images) == 0 {
			continue
		}
		count := len(a.history[i].Images)
		a.history[i].Images = nil
		marker := fmt.Sprintf("\n[Omitted %d image(s): this chat model cannot inspect images.]", count)
		if !strings.Contains(a.history[i].Content, "this chat model cannot inspect images") {
			a.history[i].Content += marker
		}
	}
}

func isVisionUnsupportedError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "at most 0 image") ||
		strings.Contains(msg, "does not support image") ||
		strings.Contains(msg, "image input is not supported") ||
		(strings.Contains(msg, "image") && strings.Contains(msg, "not supported"))
}

func (a *Agent) callOllama(ctx context.Context, learningsCtx string, events chan<- Event) (string, []ollama.ToolCall, []json.RawMessage, string, error) {
	return a.callOllamaWithReminder(ctx, learningsCtx, events, false)
}

func (a *Agent) callOllamaWithReminder(ctx context.Context, learningsCtx string, events chan<- Event, remindToAct bool) (string, []ollama.ToolCall, []json.RawMessage, string, error) {
	if err := consumeModelCall(ctx); err != nil {
		return "", nil, nil, "", err
	}
	prompt, cachePrefixBytes := a.buildSystemPromptWithCachePrefix(ctx, learningsCtx)
	if remindToAct {
		prompt += "\n\n" + intentNudgeMsg
	}
	if catalogFromContext(ctx) != nil {
		prompt += "\n\nPrism tool loading is active: exec_command, read_file, write_file, widget, cron, prism_help and tool_catalog are initially visible when permitted. Other permitted tools require tool_catalog load before use. Load exact names directly when known from this prompt or the user; list only if names are unknown. Load related tools together. Loaded tools appear on the next model call."
	}

	tools, cacheToolPrefixCount := a.buildToolListWithCachePrefix()
	if catalog := catalogFromContext(ctx); catalog != nil {
		tools, cacheToolPrefixCount = catalog.selectTools(tools)
	}

	toolJSON, _ := json.Marshal(tools)
	a.histMu.Lock()
	a.contextOverheadChars = len(prompt) + len(toolJSON)
	pruneSupersededDesktopScreenshots(a.history)
	a.histMu.Unlock()
	a.compactLiveContextIfNeeded(ctx, events)
	a.histMu.Lock()
	messages := append([]ollama.Message{{Role: "system", Content: prompt}}, a.history...)
	contextTokens := a.modelContextTokens
	maxOutputTokens := a.modelMaxOutputTokens
	a.histMu.Unlock()
	if contextTokens > 0 && a.liveHistoryChars() > a.modelInputBudgetChars() {
		return "", nil, nil, "", errors.New("the conversation does not fit this model's context window; its history was retained. Retry if summarization failed, choose a larger-context model or lighter prompt profile, or start a new conversation")
	}
	req := ollama.ChatRequest{
		TaskID:                 taskIDFromContext(ctx),
		Model:                  a.model,
		Messages:               messages,
		Tools:                  tools,
		CacheSystemPrefixBytes: cachePrefixBytes,
		CacheToolPrefixCount:   cacheToolPrefixCount,
		ClientToolCatalog:      catalogFromContext(ctx) != nil,
		NoThinking:             !a.turnThinking,
		ReasoningEffort:        a.turnReasoningEffort,
	}
	if a.channel == voiceChannel {
		// Keep a small private reasoning effort for spoken answers too: disabling
		// it entirely caused incorrect dates and time calculations on live calls.
		req.NoThinking = false
		req.ReasoningEffort = "low"
		req.NoThinkingIfUnsupported = true
	}
	req.Options.NumPredict = modelOutputReserve(contextTokens, maxOutputTokens)
	// The sources router forwards an explicit per-model num_ctx to Ollama;
	// OpenAI/Anthropic receive only the generation ceiling.

	log.Printf("[agent] → model=%q backend=%T: %d messages, %d tools, system_prompt_bytes=%d output_tokens_limit=%d", a.model, a.ollama, len(messages), len(tools), len(prompt), req.Options.NumPredict)

	historyContentBytes, toolResultBytes, toolArgumentBytes, imageBytes := historyFootprint(messages)
	scope := a.usageScope
	if scope == "" {
		scope = "main_chat"
	}
	started := time.Now()
	var measured *ollama.Usage
	complete := false
	defer func() {
		a.histMu.Lock()
		a.contextOverheadChars = len(prompt) + len(toolJSON)
		if measured != nil && measured.InputTokens != nil && *measured.InputTokens > 0 && imageBytes == 0 {
			totalBytes := len(prompt) + len(toolJSON) + historyContentBytes + toolArgumentBytes
			ratio := float64(totalBytes) / float64(*measured.InputTokens)
			if ratio < 1 {
				ratio = 1
			}
			if ratio > 4 {
				ratio = 4
			}
			a.contextCharsPerToken = ratio
		}
		a.histMu.Unlock()
		record := &ModelUsage{
			TaskID: taskIDFromContext(ctx), Scope: scope, Model: a.model, Profile: a.promptProfile(),
			DurationMS: time.Since(started).Milliseconds(), SystemBytes: len(prompt), ToolBytes: len(toolJSON),
			MessageCount: len(messages), HistoryContentBytes: historyContentBytes,
			HistoryToolResultBytes: toolResultBytes, HistoryToolArgumentBytes: toolArgumentBytes,
			HistoryImageBytes: imageBytes, Complete: complete, Usage: measured,
		}
		select {
		case events <- Event{Type: "model_usage", Usage: record}:
		case <-ctx.Done():
		}
		if a.usageRecorder != nil {
			// A stopped turn still consumed provider tokens. Persist its counter
			// independently of the cancelled request and any ephemeral child history.
			usageCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			a.usageRecorder.AddUsage(usageCtx, 0, a.sessionID, "model_request", a.model, 1, map[string]interface{}{"measurement": record})
			cancel()
		}
	}()
	var inThinking bool
	result, streamErr := collectModelStream(ctx, a.ollama, req, func(ev ollama.StreamEvent) {
		if ev.Thinking != "" {
			if !inThinking {
				events <- Event{Type: "stream", Content: "<think>"}
				inThinking = true
			}
			events <- Event{Type: "stream", Content: ev.Thinking}
		}
		if ev.Content != "" {
			if inThinking {
				events <- Event{Type: "stream", Content: "</think>"}
				inThinking = false
			}
			events <- Event{Type: "stream", Content: ev.Content}
		}
	})
	measured, complete = result.Usage, result.Complete && streamErr == nil
	if inThinking {
		events <- Event{Type: "stream", Content: "</think>"}
	}
	if streamErr != nil {
		return result.Content, nil, nil, "", streamErr
	}
	content, toolCalls, providerBlocks, doneReason := result.Content, result.ToolCalls, result.ProviderBlocks, result.DoneReason
	log.Printf("[agent] iter response: session=%s model=%q backend=%T content=%q tool_calls=%d done_reason=%q", a.sessionID, a.model, a.ollama, truncate(content, 120), len(toolCalls), doneReason)
	for i, tc := range toolCalls {
		log.Printf("[agent]   tool[%d] %s %s", i, tc.Function.Name, truncate(string(redactToolArgs(tc.Function.Arguments)), 200))
	}
	return content, toolCalls, providerBlocks, doneReason, nil
}

// isTruncation reports whether a finish reason means the model was cut off at
// the token cap / context edge (as opposed to a clean stop). Spans the three
// backends' vocabularies: Ollama "length", OpenAI "length", Anthropic "max_tokens".
func isTruncation(doneReason string) bool {
	return doneReason == "length" || doneReason == "max_tokens"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func (a *Agent) emitToolSideEffects(toolName string, rawArgs json.RawMessage, events chan<- Event) {
	var args map[string]interface{}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return
	}
	str := func(k string) string { v, _ := args[k].(string); return v }

	// plugin_load / plugin_unload are sent directly by the server.go callbacks — no duplicate here
	switch toolName {
	case "write_file", "edit_file":
		events <- Event{
			Type: "file_changed",
			Path: str("path"),
		}
	}
}

// SetBackend changes chat routing between turns. The caller must first cancel
// and await any active turn; conversation history and context hooks survive.
func (a *Agent) SetBackend(backend ollama.Backend, model string) {
	a.ollama = backend
	a.model = model
	a.histMu.Lock()
	a.modelContextTokens = 0
	a.modelMaxOutputTokens = 0
	a.contextOverheadChars = 0
	a.contextCharsPerToken = 0
	a.histMu.Unlock()
}

// ReloadStoredHistory is used by an idle browser agent after another tab completed
// a turn in the same conversation. It never deletes stored messages.
func (a *Agent) ReloadStoredHistory() {
	if a.memStore == nil {
		return
	}
	a.histMu.Lock()
	defer a.histMu.Unlock()
	a.history = nil
	a.historyLoaded = false
	a.historyGen++
}
