package server

// Per-user session scoping (Prism heavy, Phase 3). Every session a user touches
// is stored under an id prefixed with their user id ("u<id>-<name>"). The prefix
// is derived from the authenticated identity, never from client input, so a user
// cannot address another user's sessions — isolation by construction, with no
// per-query owner filter to forget. All per-session data (history, notifications,
// personality, plugins, per-session RAG) inherits the isolation transitively.
//
// The internal service identity (id 0) and legacy/no-DB mode use ids unchanged,
// preserving single-user behaviour.

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"prism/internal/memory"
)

var canonicalSessionRe = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

var userPrefixRe = regexp.MustCompile(`^u\d+-`)
var userIDPrefixRe = regexp.MustCompile(`^u\d+`)
var groupScopeInSessionRe = regexp.MustCompile(`^(?:room-|webex-|teams-)(g\d+)(?:-|$)`)

// groupScopeFromSessionID extracts the group scope ("g<id>") embedded in a
// shared-agent session id — "room-g<id>" (rooms.go) or "webex-g<id>-<roomID>"
// (webex.go) — or "" if the id carries no group token. Lets a service-token
// self-call (cron job, custom tool, widget — all authenticate with the
// deployment-wide Bearer PRISM_TOKEN) recover the group scope of the shared
// agent it's really acting on behalf of, the same way personalScopeFromSessionID
// recovers a personal "u<id>" scope for a Telegram/browser session. Without
// this, a cron job created inside a Webex/room chat and later firing against
// /api/chat resolves to an empty scope and the group's MCP/RAG become
// invisible — the model has no way to tell it's blind, it just sees fewer tools.
func groupScopeFromSessionID(sessionID string) string {
	if m := groupScopeInSessionRe.FindStringSubmatch(sessionID); m != nil {
		return m[1]
	}
	return ""
}

// personalScopeFromSessionID extracts the stable per-user scope ("u<id>") from
// a board session id ("u<id>-<board>"), or "" if the id carries no user
// prefix (legacy/service-identity sessions). Mirrors the agent's own
// personalScope() (internal/agent/executor.go) so server-side code that only
// has the session id string — not an authenticated *memory.User — can still
// resolve where that user's personal MCP servers live.
func personalScopeFromSessionID(sessionID string) string {
	if m := userIDPrefixRe.FindString(sessionID); m != "" && strings.HasPrefix(sessionID, m+"-") {
		return m
	}
	return ""
}

// userIDFromSessionID extracts the numeric id from a "u<id>-<board>" session,
// or 0 if the session carries no user prefix. Lets a caller resolve which
// real user a server-side self-call (Bearer PRISM_TOKEN, i.e. the anonymous
// service identity — see auth.go's serviceUser) is acting on behalf of, so
// group-shared resources (RAG collections, group MCP servers) scoped to that
// user's group stay reachable from cron/custom-tool/widget calls instead of
// silently resolving to the service identity's empty scope.
func userIDFromSessionID(sessionID string) int64 {
	scope := personalScopeFromSessionID(sessionID)
	if scope == "" {
		return 0
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(scope, "u"), 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// ownerPtr returns the storage owner id for a user: nil for the service identity
// (id 0) or a nil user, else a pointer to the user id.
func ownerPtr(u *memory.User) *int64 {
	if u == nil || u.ID == 0 {
		return nil
	}
	id := u.ID
	return &id
}

// sessionFor maps a client-facing session id to its per-user storage id.
// Returns ok=false when the client tries to reach a different user's namespace.
func (s *Server) sessionFor(r *http.Request, clientID string) (string, bool) {
	if bound := boundSession(r); bound != "" {
		if clientID == "" || clientID == bound {
			return bound, true
		}
		return "", false
	}
	return sessionIDForUser(currentUser(r), clientID)
}

// sessionIDForUser is shared by HTTP entry points and server-owned tools.
// A stored canonical ID must keep its uniqueness suffix on every channel.
func sessionIDForUser(u *memory.User, clientID string) (string, bool) {
	// Storage IDs already include the owner prefix (and may include a
	// uniqueness suffix). Re-sanitizing with the 32-byte name limit would
	// truncate them when the browser returns via the workspace list.
	if len(clientID) <= 128 && canonicalSessionRe.MatchString(clientID) {
		if u == nil || u.ID == 0 {
			return clientID, true
		}
		if userPrefixRe.MatchString(clientID) {
			return clientID, strings.HasPrefix(clientID, fmt.Sprintf("u%d-", u.ID))
		}
	}
	id := sanitizeSessionID(clientID)
	if id == "" {
		id = "default"
	}
	if u == nil || u.ID == 0 {
		return id, true // legacy / internal service identity: no namespacing
	}
	mine := fmt.Sprintf("u%d-", u.ID)
	if strings.HasPrefix(id, mine) {
		return id, true // already this user's namespace (idempotent round-trip)
	}
	if userPrefixRe.MatchString(id) {
		return "", false // a different user's namespace — refuse
	}
	return mine + id, true
}

// sessionDisplayName derives a friendly name for a newly created session from the
// client id ("default" → "Main").
func sessionDisplayName(clientID string) string {
	c := sanitizeSessionID(clientID)
	if c == "" || c == "default" {
		return "Main"
	}
	return clientID
}
