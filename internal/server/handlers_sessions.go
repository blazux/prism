package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"prism/internal/agent"
	"strconv"
	"strings"
	"time"

	"prism/internal/memory"
	"prism/internal/workspace"
)

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	status := s.docker.WorkspaceStatus(r.Context())
	json.NewEncoder(w).Encode(map[string]interface{}{
		"container": status,
		"model":     s.cfg.Model,
	})
}

// ─── Sessions API ─────────────────────────────────────────────────────────────

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	s.mu.RLock()
	ms := s.memStore
	s.mu.RUnlock()
	if ms == nil {
		http.Error(w, "memory store not available", 503)
		return
	}

	owner := ownerPtr(currentUser(r))
	switch r.Method {
	case "GET":
		w.Header().Set("Cache-Control", "no-store")
		sessions, err := ms.ListSessions(r.Context(), owner)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		// Dedicated clients reach their conversations by id. Keep them out of
		// the web workspace picker without changing their history or widgets.
		visible := sessions[:0]
		for _, sess := range sessions {
			if sess.Surface == memory.SessionSurfaceDesktop && r.URL.Query().Get("includeSystem") != "1" {
				continue
			}
			switch userPrefixRe.ReplaceAllString(sess.ID, "") {
			case "assistant", "telegram":
				if r.URL.Query().Get("includeSystem") != "1" {
					continue
				}
			}
			visible = append(visible, sess)
		}
		rows := make([]map[string]any, 0, len(visible))
		s.runsMu.Lock()
		for _, session := range visible {
			row := map[string]any{"id": session.ID, "name": session.Name, "surface": session.Surface, "createdAt": session.CreatedAt}
			if run := s.runs[runKey(&Client{user: currentUser(r), sessionID: session.ID})]; run != nil {
				run.mu.Lock()
				row["runStatus"] = run.status
				run.mu.Unlock()
			} else if s.agentJobsLocked(session.ID) > 0 {
				row["runStatus"] = "running"
			}
			rows = append(rows, row)
		}
		s.runsMu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"sessions": rows})

	case "POST":
		var body struct {
			Name    string          `json:"name"`
			Surface json.RawMessage `json:"surface"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
			http.Error(w, "name required", 400)
			return
		}
		surface := memory.SessionSurfaceWeb
		if len(body.Surface) > 0 {
			var value string
			if json.Unmarshal(body.Surface, &value) != nil || !validSessionSurface(value) {
				http.Error(w, "invalid surface", http.StatusBadRequest)
				return
			}
			surface = value
		}
		// Creation starts from a display name; subsequent requests carry an
		// exact storage id, which may be longer because of a unique suffix.
		id, ok := s.sessionFor(r, sanitizeSessionID(body.Name))
		if !ok || id == "" {
			http.Error(w, "invalid name", 400)
			return
		}
		// Ensure uniqueness within this user's sessions by appending a suffix.
		existing, _ := ms.ListSessions(r.Context(), owner)
		taken := make(map[string]bool)
		for _, s := range existing {
			taken[s.ID] = true
		}
		base := id
		for i := 2; taken[id]; i++ {
			id = fmt.Sprintf("%s-%d", base, i)
		}
		if err := ms.CreateSession(r.Context(), id, body.Name, surface, owner); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		s.runsMu.Lock()
		delete(s.deletingSessions, id)
		s.runsMu.Unlock()
		os.MkdirAll(filepath.Join(s.cfg.PluginDir, id), 0755)
		json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "name": body.Name, "surface": surface})

	default:
		http.Error(w, "method not allowed", 405)
	}
}

func (s *Server) handleSessionByID(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	rawID := strings.TrimPrefix(r.URL.Path, "/api/sessions/")
	if strings.HasSuffix(rawID, "/activity") {
		s.handleWorkspaceActivity(w, r, strings.TrimSuffix(rawID, "/activity"))
		return
	}
	if rawID == "" {
		http.Error(w, "missing id", 400)
		return
	}
	// Scope to the caller: rejects another user's session id (Phase 3).
	id, ok := s.sessionFor(r, rawID)
	if !ok {
		http.Error(w, "forbidden", 403)
		return
	}

	s.mu.RLock()
	ms := s.memStore
	s.mu.RUnlock()
	if ms == nil {
		http.Error(w, "memory store not available", 503)
		return
	}

	switch r.Method {
	case "DELETE":
		var body struct {
			Resources []string `json:"resources"`
		}
		if r.ContentLength != 0 {
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
				http.Error(w, "invalid cleanup selection", 400)
				return
			}
		}
		if id == "default" {
			http.Error(w, "cannot delete the default session", 400)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		release, err := s.quiesceSession(ctx, &Client{user: currentUser(r), sessionID: id})
		if err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
		deleted := false
		defer func() { release(deleted) }()
		result, err := s.resourceExecutor(r, id).DeleteDashboard(ctx, body.Resources, func() error {
			root, err := os.OpenRoot(s.cfg.WorkspaceDir)
			if err != nil {
				return err
			}
			defer root.Close()
			if rel, err := filepath.Rel(s.cfg.WorkspaceDir, filepath.Join(s.cfg.PluginDir, id)); err == nil && !strings.HasPrefix(rel, "..") {
				if err := root.RemoveAll(rel); err != nil {
					return err
				}
			} else {
				// Standalone deployments may configure plugins outside WorkspaceDir.
				if err := workspace.RemoveAll(s.cfg.PluginDir, id); err != nil {
					return err
				}
			}
			return ms.DeleteSession(ctx, id)
		})
		if err != nil {
			w.WriteHeader(409)
			json.NewEncoder(w).Encode(map[string]any{"error": err.Error(), "cleanup": result})
			return
		}
		deleted = true
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(result)

	case "PATCH":
		var body struct {
			Name    *string         `json:"name"`
			Surface json.RawMessage `json:"surface"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || (body.Name == nil && len(body.Surface) == 0) || (body.Name != nil && *body.Name == "") {
			http.Error(w, "name or surface required", http.StatusBadRequest)
			return
		}
		var surface *string
		if len(body.Surface) > 0 {
			var value string
			if json.Unmarshal(body.Surface, &value) != nil || !validSessionSurface(value) {
				http.Error(w, "invalid surface", http.StatusBadRequest)
				return
			}
			surface = &value
		}
		session, exists, err := ms.UpdateSession(r.Context(), id, body.Name, surface, ownerPtr(currentUser(r)))
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if !exists {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(session)

	default:
		http.Error(w, "method not allowed", 405)
	}
}

func validSessionSurface(surface string) bool {
	return surface == memory.SessionSurfaceWeb || surface == memory.SessionSurfaceDesktop
}

// loadPersonality returns a session's OWN editable adaptation. The shared base
// personality (memory.KeyPersonalityBase) is layered under it by the agent (see
// agent.loadProfile), so this must NOT include the base.
func loadPersonality(ctx context.Context, ms *memory.Store, sessionID string) string {
	if ms == nil {
		return ""
	}
	if p, ok, err := ms.GetConfig(ctx, memory.KeyPersonality+"_"+sessionID); err == nil && ok {
		return p
	}
	return ""
}

// handlePersonality reads/writes a workspace's editable personality (the same
// value the agent edits via update_system_prompt). GET ?session=ID, POST body
// {personality}. Takes effect on the session's next chat connection.
func (s *Server) handlePersonality(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	s.mu.RLock()
	ms := s.memStore
	s.mu.RUnlock()
	if ms == nil {
		http.Error(w, "memory store not available", http.StatusServiceUnavailable)
		return
	}
	sessionID, ok := s.sessionFor(r, r.URL.Query().Get("session"))
	if !ok {
		http.Error(w, "forbidden", 403)
		return
	}
	key := memory.KeyPersonality + "_" + sessionID
	switch r.Method {
	case "GET":
		p, _, _ := ms.GetConfig(r.Context(), key)
		json.NewEncoder(w).Encode(map[string]interface{}{"personality": p})
	case "POST":
		var b struct {
			Personality string `json:"personality"`
		}
		if json.NewDecoder(r.Body).Decode(&b) != nil {
			http.Error(w, "bad body", 400)
			return
		}
		if err := ms.SetConfig(r.Context(), key, b.Personality); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"ok": true})
	default:
		http.Error(w, "method not allowed", 405)
	}
}

// handleAgentPersonality reads/writes the caller's base personality (layered
// under every one of their sessions). GET -> {personality}; POST {personality}.
func (s *Server) handleAgentPersonality(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	ms := s.userStore(r)
	if ms == nil {
		http.Error(w, "memory store not available", http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case "GET":
		p, _, _ := ms.GetConfig(r.Context(), memory.KeyPersonalityBase)
		json.NewEncoder(w).Encode(map[string]interface{}{"personality": p})
	case "POST":
		var b struct {
			Personality string `json:"personality"`
		}
		if json.NewDecoder(r.Body).Decode(&b) != nil {
			http.Error(w, "bad body", 400)
			return
		}
		if err := ms.SetConfig(r.Context(), memory.KeyPersonalityBase, b.Personality); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"ok": true})
	default:
		http.Error(w, "method not allowed", 405)
	}
}

// handleAgentName reads/writes the caller's agent name. GET -> {name}; POST {name}.
func (s *Server) handleAgentName(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	ms := s.userStore(r)
	if ms == nil {
		http.Error(w, "memory store not available", http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case "GET":
		name, _, _ := ms.GetConfig(r.Context(), memory.KeyAgentName)
		json.NewEncoder(w).Encode(map[string]interface{}{"name": name})
	case "POST":
		var b struct {
			Name string `json:"name"`
		}
		if json.NewDecoder(r.Body).Decode(&b) != nil {
			http.Error(w, "bad body", 400)
			return
		}
		if err := ms.SetConfig(r.Context(), memory.KeyAgentName, strings.TrimSpace(b.Name)); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"ok": true})
	default:
		http.Error(w, "method not allowed", 405)
	}
}

// handleAgentLimits reads/writes the caller's agent turn budget (Settings › Agent).
// GET -> {maxIterations, thinking, leanPrompt, reasoningEffort, reasoningEfforts, default, min, max};
// POST {maxIterations, thinking, leanPrompt, reasoningEffort} (reasoningEffort "" = server default).
// maxIterations 0 = built-in default. Applied by Agent.loadProfile on the next turn.
func (s *Server) handleAgentLimits(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	ms := s.userStore(r)
	if ms == nil {
		http.Error(w, "memory store not available", http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case "GET":
		maxIter := 0
		if v, ok, _ := ms.GetConfig(r.Context(), memory.KeyAgentMaxIterations); ok {
			maxIter, _ = strconv.Atoi(strings.TrimSpace(v))
		}
		thinking := true
		if v, ok, _ := ms.GetConfig(r.Context(), memory.KeyAgentThinking); ok && strings.TrimSpace(v) == "off" {
			thinking = false
		}
		lean := false
		if v, ok, _ := ms.GetConfig(r.Context(), memory.KeyAgentLeanPrompt); ok && strings.TrimSpace(v) == "on" {
			lean = true
		}
		profile, _, _ := ms.GetConfig(r.Context(), memory.KeyAgentPromptProfile)
		effort := ""
		if v, ok, _ := ms.GetConfig(r.Context(), memory.KeyAgentReasoningEffort); ok {
			effort = agent.NormalizeReasoningEffort(v)
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"maxIterations": maxIter, "thinking": thinking, "leanPrompt": memory.ResolvePromptProfile(profile, lean) != "guided", "promptProfile": memory.ResolvePromptProfile(profile, lean),
			"reasoningEffort": effort, "reasoningEfforts": agent.ReasoningEfforts,
			"default": agent.DefaultMaxIterations, "min": agent.MinMaxIterations, "max": agent.MaxMaxIterations,
		})
	case "POST":
		var b struct {
			MaxIterations   int     `json:"maxIterations"`
			Thinking        *bool   `json:"thinking"`
			PromptProfile   *string `json:"promptProfile"`
			LeanPrompt      *bool   `json:"leanPrompt"`
			ReasoningEffort string  `json:"reasoningEffort"`
		}
		if json.NewDecoder(r.Body).Decode(&b) != nil {
			http.Error(w, "bad body", 400)
			return
		}
		profile, _, _ := ms.GetConfig(r.Context(), memory.KeyAgentPromptProfile)
		legacy, _, _ := ms.GetConfig(r.Context(), memory.KeyAgentLeanPrompt)
		profile = memory.ResolvePromptProfile(profile, legacy == "on")
		if b.PromptProfile != nil {
			if !memory.ValidPromptProfile(*b.PromptProfile) {
				writeErr(w, 400, "promptProfile must be guided, standard or minimal")
				return
			}
			profile = *b.PromptProfile
		} else if b.LeanPrompt != nil {
			profile = memory.ResolvePromptProfile("", *b.LeanPrompt)
		}
		maxIter := agent.ClampIterations(b.MaxIterations)
		mv := ""
		if maxIter > 0 {
			mv = strconv.Itoa(maxIter)
		}
		if err := ms.SetConfig(r.Context(), memory.KeyAgentMaxIterations, mv); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		tv := "on"
		if b.Thinking != nil && !*b.Thinking {
			tv = "off"
		}
		if err := ms.SetConfig(r.Context(), memory.KeyAgentThinking, tv); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		lv := "off"
		if profile != "guided" {
			lv = "on"
		}
		if err := ms.SetConfig(r.Context(), memory.KeyAgentLeanPrompt, lv); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if err := ms.SetConfig(r.Context(), memory.KeyAgentPromptProfile, profile); err != nil {
			writeErr(w, 500, "cannot save prompt profile")
			return
		}
		ev := agent.NormalizeReasoningEffort(b.ReasoningEffort)
		if err := ms.SetConfig(r.Context(), memory.KeyAgentReasoningEffort, ev); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"ok": true, "maxIterations": maxIter, "thinking": tv == "on", "leanPrompt": lv == "on", "promptProfile": profile, "reasoningEffort": ev})
	default:
		http.Error(w, "method not allowed", 405)
	}
}

// ─── Secrets API ──────────────────────────────────────────────────────────────

// sanitizeSessionID turns a string into a safe session ID slug.
func sanitizeSessionID(s string) string {
	var sb strings.Builder
	prevHyphen := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
			prevHyphen = false
		} else if !prevHyphen && sb.Len() > 0 {
			sb.WriteRune('-')
			prevHyphen = true
		}
	}
	id := strings.TrimRight(sb.String(), "-")
	if len(id) > 32 {
		id = id[:32]
	}
	return id
}

// ─── Plugin restore ───────────────────────────────────────────────────────────
