package server

import (
	"context"
	"strings"
)

// refreshHistory is called by the owning read pump between turns. Peer resets
// only set flags, so no other connection mutates an agent that is being reused.
func (c *Client) refreshHistory() {
	c.mu.Lock()
	reset, stale := c.historyReset, c.historyStale
	c.historyReset, c.historyStale = false, false
	c.mu.Unlock()
	if c.ag == nil {
		return
	}
	if reset {
		c.ag.ForgetHistory()
	} else if stale {
		c.ag.ReloadStoredHistory()
	}
}

// resetConversation waits for conversation writers before clearing once, then
// invalidates every connected view of the same stored conversation. Widgets,
// their independent tool calls, files and saved memories are unaffected.
func (s *Server) resetConversation(ctx context.Context, c *Client) error {
	release, err := s.quiesceSessionWork(ctx, c, true)
	if err != nil {
		return err
	}
	defer release(false)
	c.cancelActive()
	if err := c.ag.ResetHistory(); err != nil {
		return err
	}

	s.runsMu.Lock()
	// A no-database deployment keeps completed run events in memory. Those
	// must not resurrect the erased transcript when a new tab reconnects.
	for key := range s.completedRuns {
		if strings.HasSuffix(key, ":"+c.sessionID) {
			delete(s.completedRuns, key)
		}
	}
	s.mu.RLock()
	peers := make([]*Client, 0)
	found := false
	for peer := range s.clients {
		if peer.sessionID == c.sessionID {
			peers = append(peers, peer)
			found = found || peer == c
		}
	}
	s.mu.RUnlock()
	if !found {
		peers = append(peers, c)
	}
	for _, peer := range peers {
		peer.mu.Lock()
		peer.historyReset = true
		peer.historyStale = false
		peer.mu.Unlock()
	}
	s.runsMu.Unlock()
	for _, peer := range peers {
		// A slow tab must not hold the global run lock or delay clearing.
		// sendRaw closes an overflowing transport; reconnect reloads the
		// authoritative, already-cleared transcript.
		peer.sendRaw([]byte(`{"type":"chat_reset"}`))
	}
	return nil
}
