package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// chatRun owns execution; browser Clients are replaceable subscribers. All maps
// belong to one Server (one hosted tenant). Keys additionally include user ID.
type chatRun struct {
	done           chan struct{}
	approvalManual bool // immutable policy snapshot for this task
	children       map[string]*childTask
	childrenDone   sync.WaitGroup

	mu             sync.Mutex
	owner          *Client
	subscribers    map[*Client]bool
	history        json.RawMessage
	events         []json.RawMessage
	bytes          int
	cancel         context.CancelFunc
	failed         bool
	overflowed     bool
	status         string
	request        string
	requestID      string
	messageID      int64
	recentTools    []activityTool // bounded progress metadata; no arguments or outputs
	startedAt      time.Time
	lastActivityAt time.Time
	finishedAt     time.Time
	secret         json.RawMessage
	approvals      map[string]json.RawMessage
}

func runKey(c *Client) string {
	var uid int64
	if c.user != nil {
		uid = c.user.ID
	}
	return fmt.Sprintf("%d:%s", uid, c.sessionID)
}
func runStateKey(c *Client) string {
	return fmt.Sprintf("chat_run_%x", sha256.Sum256([]byte(runKey(c))))
}
func (c *Client) currentRun() *chatRun { c.runMu.RLock(); defer c.runMu.RUnlock(); return c.run }
func (c *Client) setRun(r *chatRun)    { c.runMu.Lock(); c.run = r; c.runMu.Unlock() }
func (c *Client) isDisconnected() bool {
	c.transportMu.RLock()
	defer c.transportMu.RUnlock()
	return c.disconnected
}
func (c *Client) sendRaw(b []byte) {
	if c.isDisconnected() {
		return
	}
	select {
	case c.send <- b:
	default:
		if c.conn != nil {
			_ = c.conn.Close()
		}
	} // reconnect gets an authoritative snapshot
}
func (r *chatRun) broadcastLocked(v any) {
	b, _ := json.Marshal(v)
	for c := range r.subscribers {
		c.sendRaw(b)
	}
}
func (c *Client) publishRun(v any) bool {
	r := c.currentRun()
	if r == nil || r.owner != c {
		return false
	}
	b, err := json.Marshal(v)
	if err != nil {
		return true
	}
	var kind struct {
		Type    string `json:"type"`
		ID      string `json:"id"`
		Tool    string `json:"tool"`
		IsError bool   `json:"is_error"`
	}
	_ = json.Unmarshal(b, &kind)
	// Browser editor RPCs belong strictly to the initiating tab, never a reattached one.
	if kind.Type == "editor_request" || kind.Type == "file_content" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// File listings are replaceable UI state, not conversation history. A new
	// connection already receives a file invalidation before attachRun. Caching large
	// source trees here used to cancel the agent after otherwise successful edits.
	if kind.Type == "file_tree" {
		for peer := range r.subscribers {
			peer.sendRaw(b)
		}
		return true
	}
	if r.overflowed {
		return true
	}
	r.lastActivityAt = time.Now().UTC()
	switch kind.Type {
	case "tool_use":
		r.recentTools = append(r.recentTools, activityTool{ID: kind.ID, Tool: kind.Tool, Status: "running"})
		if len(r.recentTools) > 8 {
			r.recentTools = r.recentTools[1:]
		}
	case "tool_result":
		for i := range r.recentTools {
			if r.recentTools[i].ID == kind.ID {
				r.recentTools[i].Status = "completed"
				if kind.IsError {
					r.recentTools[i].Status = "failed"
				}
			}
		}
	case "secret_request":
		r.secret = b
		r.status = "waiting_for_input"
	case "approval_request":
		if r.approvals == nil {
			r.approvals = make(map[string]json.RawMessage)
		}
		r.approvals[kind.ID] = b
		r.status = "waiting_for_approval"
	case "error":
		r.failed = true
	}
	if kind.Type != "secret_request" && kind.Type != "approval_request" {
		if r.bytes+len(b) > 16<<20 {
			r.failed = true
			r.overflowed = true
			failure := map[string]any{"type": "error", "content": "The task exceeded the conversation replay limit and was stopped. Review the results before continuing."}
			diagnostic, _ := json.Marshal(failure)
			r.events = append(r.events, diagnostic)
			r.bytes += len(diagnostic)
			r.broadcastLocked(failure)
			log.Printf("[chat-run] replay limit reached: session=%q retained_bytes=%d event_type=%q event_bytes=%d", c.sessionID, r.bytes, kind.Type, len(b))
			r.cancel()
			return true
		}
		r.events = append(r.events, b)
		r.bytes += len(b)
	}
	for peer := range r.subscribers {
		peer.sendRaw(b)
	}
	return true
}
func (s *Server) historySnapshot(c *Client) json.RawMessage {
	tmp := &Client{send: make(chan []byte, 1)}
	s.sendHistory(s.runtimeContext(), tmp, c.sessionID)
	select {
	case b := <-tmp.send:
		return b
	default:
		return json.RawMessage(`{"type":"chat_history","messages":[]}`)
	}
}
func (s *Server) runActive(c *Client) bool {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	return s.runs[runKey(c)] != nil
}
func (s *Server) beginRun(c *Client, cancel context.CancelFunc, content string, images []string) (*chatRun, error) {
	return s.beginRunRequest(c, cancel, content, images, "", "")
}

func (s *Server) beginRunRequest(c *Client, cancel context.CancelFunc, content string, images []string, requestID, digest string) (*chatRun, error) {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	if s.runs == nil {
		s.runs = make(map[string]*chatRun)
	}
	if s.runs[runKey(c)] != nil {
		return nil, fmt.Errorf("a task is already running in this conversation")
	}
	if s.deletingSessions[c.sessionID] {
		return nil, fmt.Errorf("this conversation is unavailable during workspace maintenance")
	}
	// Consume invalidations under the same gate as run creation. A chat may
	// have been preparing while another tab cleared the conversation.
	c.refreshHistory()
	active := 0
	for _, r := range s.runs {
		if (r.owner.user == nil && c.user == nil) || (r.owner.user != nil && c.user != nil && r.owner.user.ID == c.user.ID) {
			active++
		}
	}
	if active >= 4 || len(s.runs) >= 16 {
		return nil, fmt.Errorf("too many running tasks; wait or stop one first")
	}
	history := s.historySnapshot(c)
	var messageID int64
	if requestID != "" {
		saved := content
		if len(images) > 0 {
			saved += fmt.Sprintf(" [%d image(s) attached]", len(images))
		}
		var err error
		messageID, err = s.claimChatRequest(c.sessionID, requestID, digest, saved)
		if err != nil {
			return nil, err
		}
	}
	delete(s.completedRuns, runKey(c))
	c.mu.Lock()
	manual := c.approvalManual
	c.mu.Unlock()
	r := &chatRun{done: make(chan struct{}), approvalManual: manual, owner: c, subscribers: map[*Client]bool{c: true}, history: history, cancel: cancel, status: "running", request: activityText(content), requestID: requestID, messageID: messageID}
	r.startedAt = time.Now().UTC()
	r.lastActivityAt = r.startedAt
	if err := s.saveWorkMetadata(s.runtimeContext(), c, metadataFromRun(r, "running")); err != nil {
		if requestID != "" {
			s.finishChatRequest(c.sessionID, requestID, "failed")
		}
		return nil, fmt.Errorf("could not record task state")
	}
	user, _ := json.Marshal(map[string]any{"type": "run_user", "content": content, "images": images})
	r.events = append(r.events, user)
	r.bytes = len(user)
	c.setRun(r)
	s.mu.RLock()
	peers := make([]*Client, 0, len(s.clients))
	for peer := range s.clients {
		if peer != c && !peer.voice && runKey(peer) == runKey(c) {
			peers = append(peers, peer)
		}
	}
	s.mu.RUnlock()
	for _, peer := range peers {
		peer.setRun(r)
		r.subscribers[peer] = true
		peer.sendJSON(map[string]any{"type": "run_replay", "history": r.history, "events": r.events, "status": "running"})
	}
	s.runs[runKey(c)] = r
	r.broadcastLocked(map[string]any{"type": "run_status", "status": "running"})
	return r, nil
}
func (s *Server) attachRun(c *Client) {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	if r := s.runs[runKey(c)]; r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		c.setRun(r)
		r.subscribers[c] = true
		c.sendJSON(map[string]any{"type": "run_replay", "history": r.history, "events": r.events, "status": r.status})
		r.owner.mu.Lock()
		secret := r.owner.pendingSecretCh != nil
		pending := make(map[string]bool)
		for id := range r.owner.approvals {
			pending[id] = true
		}
		r.owner.mu.Unlock()
		if secret && r.secret != nil {
			c.sendRaw(r.secret)
		}
		for id, b := range r.approvals {
			if pending[id] {
				c.sendRaw(b)
			}
		}
	} else {
		if completed := s.completedRuns[runKey(c)]; completed != nil {
			c.sendJSON(map[string]any{"type": "run_replay", "history": completed.history, "events": completed.events, "status": completed.status})
			return
		}
		s.sendHistory(s.runtimeContext(), c, c.sessionID)
		status := "idle"
		if ms := s.store(); ms != nil {
			if v, ok, _ := ms.GetConfig(s.runtimeContext(), runStateKey(c)); ok {
				status = v
				if v == "running" {
					status = "interrupted"
				}
			}
		}
		c.sendJSON(map[string]any{"type": "run_status", "status": status})
	}
}
func (s *Server) detachRun(c *Client) {
	c.transportMu.Lock()
	c.disconnected = true
	c.transportMu.Unlock()
	if r := c.currentRun(); r != nil {
		r.mu.Lock()
		delete(r.subscribers, c)
		r.mu.Unlock()
	}
}
func (s *Server) finishRun(r *chatRun, ctx context.Context) {
	ms := s.store()
	shuttingDown := s.runtimeContext().Err() != nil
	r.mu.Lock()
	for _, child := range r.children {
		child.cancel()
	}
	r.mu.Unlock()
	r.childrenDone.Wait()
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	status := "completed"
	if r.failed {
		status = "failed"
	}
	if ctx.Err() != nil && !r.failed {
		status = "stopped"
		if ctx.Err() == context.DeadlineExceeded {
			status = "timed_out"
		}
	}
	if shuttingDown {
		status = "interrupted"
	}
	if r.requestID != "" {
		s.finishChatRequest(r.owner.sessionID, r.requestID, status)
	}
	// Use a bounded persistence context even while shutdown cancels execution.
	save, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if ms != nil {
		r.finishedAt = time.Now().UTC()
		r.lastActivityAt = r.finishedAt
		_ = s.saveWorkMetadata(save, r.owner, metadataFromRun(r, status))
		for _, raw := range r.events {
			var ev struct{ Type, Content string }
			if json.Unmarshal(raw, &ev) == nil && ev.Type == "error" {
				s.recordChatError(save, r.owner.sessionID, ev.Content)
			}
		}
	}
	r.broadcastLocked(map[string]any{"type": "run_status", "status": status})
	for c := range r.subscribers {
		if c != r.owner {
			c.mu.Lock()
			c.historyStale = true
			c.mu.Unlock()
		}
		c.setRun(nil)
	}
	r.owner.setRun(nil)
	if ms == nil {
		if s.completedRuns == nil {
			s.completedRuns = make(map[string]*chatRun)
		}
		if len(s.completedRuns) >= 8 {
			for key := range s.completedRuns {
				delete(s.completedRuns, key)
				break
			}
		}
		s.completedRuns[runKey(r.owner)] = &chatRun{history: r.history, events: r.events, status: status}
	}
	delete(s.runs, runKey(r.owner))
	if r.done != nil {
		close(r.done)
	}
}

// Quiesce before removing a dashboard: cancellation alone does not guarantee
// its parent/subagents have stopped writing. The gate prevents a new run from
// starting between cancellation and deletion.
func (s *Server) quiesceSession(ctx context.Context, c *Client) (func(bool), error) {
	return s.quiesceSessionWork(ctx, c, false)
}

// conversationOnly keeps independent widget tool calls running when clearing
// chat, while both paths block new work until their mutation is complete.
func (s *Server) quiesceSessionWork(ctx context.Context, c *Client, conversationOnly bool) (func(bool), error) {
	key := c.sessionID
	s.runsMu.Lock()
	if s.deletingSessions == nil {
		s.deletingSessions = map[string]bool{}
	}
	if s.deletingSessions[key] {
		s.runsMu.Unlock()
		return nil, fmt.Errorf("workspace maintenance already in progress")
	}
	s.deletingSessions[key] = true
	var pending []<-chan struct{}
	// One physical dashboard can also be used by a service-token caller.
	// Cancel all principals, then wait outside runsMu so completion can proceed.
	for _, r := range s.runs {
		if r.owner.sessionID == key {
			r.cancel()
			pending = append(pending, r.done)
		}
	}
	for job := range s.sessionJobs[key] {
		if conversationOnly && !job.agentTurn {
			continue
		}
		job.cancel()
		pending = append(pending, job.done)
	}
	s.runsMu.Unlock()
	release := func(deleted bool) {
		s.runsMu.Lock()
		if !deleted {
			delete(s.deletingSessions, key)
		}
		for run := range s.completedRuns {
			if strings.HasSuffix(run, ":"+key) {
				delete(s.completedRuns, run)
			}
		}
		s.runsMu.Unlock()
	}
	for _, done := range pending {
		select {
		case <-done:
		case <-ctx.Done():
			release(false)
			return nil, fmt.Errorf("agent has not stopped yet; retry the operation: %w", ctx.Err())
		}
	}
	if !conversationOnly && s.docker != nil {
		if err := s.docker.CheckExecutions(ctx, key); err != nil {
			release(false)
			return nil, err
		}
	}
	return release, nil
}

// Both agent turns and direct tool calls own work in a dashboard. All must
// finish before deletion; only agent turns contribute to the agent indicator.
type sessionJob struct {
	cancel    context.CancelFunc
	done      chan struct{}
	agentTurn bool
	work      *workMetadata // optional parent headless metadata; guarded by runsMu
}

func (s *Server) beginSessionJob(ctx context.Context, session string) (context.Context, func(), error) {
	return s.beginSessionWork(ctx, session, false)
}

func (s *Server) beginAgentJob(ctx context.Context, session string) (context.Context, func(), error) {
	return s.beginSessionWork(ctx, session, true)
}

// Caller holds runsMu. Widget/cron tool calls remain tracked for cancellation,
// but are not agent conversations even when a tool internally uses a model.
func (s *Server) agentJobsLocked(session string) int {
	count := 0
	for job := range s.sessionJobs[session] {
		if job.agentTurn {
			count++
		}
	}
	return count
}

func (s *Server) beginSessionWork(ctx context.Context, session string, agentTurn bool) (context.Context, func(), error) {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	if s.deletingSessions[session] {
		return nil, nil, fmt.Errorf("workspace is being deleted or has been deleted")
	}
	ctx, cancel := context.WithCancel(ctx)
	job := &sessionJob{cancel: cancel, done: make(chan struct{}), agentTurn: agentTurn}
	if agentTurn {
		ctx = context.WithValue(ctx, agentJobContextKey{}, job)
	}
	if s.sessionJobs == nil {
		s.sessionJobs = make(map[string]map[*sessionJob]bool)
	}
	if s.sessionJobs[session] == nil {
		s.sessionJobs[session] = make(map[*sessionJob]bool)
	}
	s.sessionJobs[session][job] = true
	return ctx, func() {
		cancel()
		s.runsMu.Lock()
		defer s.runsMu.Unlock()
		delete(s.sessionJobs[session], job)
		if len(s.sessionJobs[session]) == 0 {
			delete(s.sessionJobs, session)
		}
		close(job.done)
	}, nil
}
func (s *Server) cancelRun(c *Client) {
	s.runsMu.Lock()
	r := s.runs[runKey(c)]
	s.runsMu.Unlock()
	if r != nil {
		r.owner.cancelActive()
	}
}
func (s *Server) routeRunControl(c *Client, msg WSMessage) bool {
	switch msg.Type {
	case "secret_response", "approval_response", "approval_mode":
	default:
		return false
	}
	r := c.currentRun()
	if r == nil {
		return false
	}
	if msg.Type == "approval_mode" {
		c.mu.Lock()
		c.approvalManual = msg.Content == "manual" // the next task; this run keeps its snapshot
		c.mu.Unlock()
		return true
	}
	owner := r.owner
	owner.mu.Lock()
	switch msg.Type {
	case "secret_response":
		if msg.ID == "" || msg.ID != owner.pendingSecretID {
			owner.mu.Unlock()
			return true
		}
		ch := owner.pendingSecretCh
		owner.pendingSecretCh = nil
		owner.mu.Unlock()
		if ch != nil {
			select {
			case ch <- msg.Content:
			default:
			}
		}
	case "approval_response":
		ch := owner.approvals[msg.ID]
		if ch == nil {
			owner.mu.Unlock()
			return true
		}
		// Keep the registered channel until the waiter consumes the verdict.
		if msg.ID == owner.pendingApprovalID {
			owner.pendingApproval = nil
			owner.pendingApprovalID = ""
		}
		owner.mu.Unlock()
		if ch != nil {
			select {
			case ch <- msg.Content == "approve":
			default:
			}
		}
	}
	r.mu.Lock()
	if msg.Type == "secret_response" {
		r.secret = nil
	}
	if msg.Type == "approval_response" {
		delete(r.approvals, msg.ID)
	}
	r.status = "running"
	if r.secret != nil {
		r.status = "waiting_for_input"
	}
	if len(r.approvals) > 0 {
		r.status = "waiting_for_approval"
	}
	r.broadcastLocked(map[string]any{"type": "run_status", "status": r.status})
	r.mu.Unlock()
	return true
}
