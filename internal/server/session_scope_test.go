package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"prism/internal/memory"
)

func reqAs(u *memory.User) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	if u != nil {
		r = withUser(r, u)
	}
	return r
}

func TestSessionFor(t *testing.T) {
	s := &Server{}
	u2 := &memory.User{ID: 2, Role: memory.RoleMember}

	if id, ok := s.sessionFor(reqAs(u2), "default"); !ok || id != "u2-default" {
		t.Errorf(`default → got (%q,%v), want ("u2-default",true)`, id, ok)
	}
	// Idempotent: a round-tripped storage id isn't double-prefixed.
	if id, ok := s.sessionFor(reqAs(u2), "u2-default"); !ok || id != "u2-default" {
		t.Errorf(`u2-default → got (%q,%v), want ("u2-default",true)`, id, ok)
	}
	// A different user's namespace is refused (the key isolation property).
	if _, ok := s.sessionFor(reqAs(u2), "u3-secret"); ok {
		t.Error("u2 must not be able to address u3's session")
	}
	// A user-named session that merely starts with 'u' but not u<digits>- is fine.
	if id, ok := s.sessionFor(reqAs(u2), "underground"); !ok || id != "u2-underground" {
		t.Errorf(`underground → got (%q,%v), want ("u2-underground",true)`, id, ok)
	}
	// Legacy (nil user) and the internal service identity pass through unchanged.
	if id, ok := s.sessionFor(reqAs(nil), "default"); !ok || id != "default" {
		t.Errorf(`nil user → got (%q,%v), want ("default",true)`, id, ok)
	}
	if id, ok := s.sessionFor(reqAs(serviceUser), "foo"); !ok || id != "foo" {
		t.Errorf(`service → got (%q,%v), want ("foo",true)`, id, ok)
	}
}

// groupScopeFromSessionID must recover "g<id>" from every real shared-agent
// session shape (webex.go, rooms.go) and nothing from unrelated ids — a cron
// job's service-token self-call depends on this to see the group's RAG/MCP.
func TestGroupScopeFromSessionID(t *testing.T) {
	cases := []struct{ sessionID, want string }{
		{"webex-g3-Y2lzY29zcGFyazovL3Vz", "g3"},
		{"room-g3", "g3"},
		{"teams-g3-abc123", "g3"},
		{"webex", ""}, // the literal bug this exists to catch
		{"default", ""},
		{"u5-telegram", ""}, // personal, not a group scope
	}
	for _, c := range cases {
		if got := groupScopeFromSessionID(c.sessionID); got != c.want {
			t.Errorf("groupScopeFromSessionID(%q)=%q, want %q", c.sessionID, got, c.want)
		}
	}
}

func TestLongSessionIDRoundTrip(t *testing.T) {
	s := &Server{}
	user := &memory.User{ID: 42}
	id, ok := s.sessionFor(reqAs(user), "a-workspace-name-with-thirty-two-characters")
	if !ok {
		t.Fatal("initial session rejected")
	}
	for _, stored := range []string{id, id + "-2"} {
		roundtrip, ok := s.sessionFor(reqAs(user), stored)
		if !ok || roundtrip != stored {
			t.Fatalf("workspace return changed %q to %q", stored, roundtrip)
		}
		if _, ok := s.sessionFor(reqAs(&memory.User{ID: 43}), stored); ok {
			t.Fatal("cross-user access allowed")
		}
	}
}

func TestLongMonoSessionIDRoundTrip(t *testing.T) {
	s := &Server{}
	for _, u := range []*memory.User{nil, serviceUser} {
		for _, id := range []string{"prism-desktop-01234567-espace-de", "prism-desktop-01234567-espace-de-2", "prism-desktop-01234567-espace-de-3"} {
			if got, ok := s.sessionFor(reqAs(u), id); !ok || got != id {
				t.Fatalf("stored mono id %q became %q (allowed=%v)", id, got, ok)
			}
		}
	}
	// An unprefixed canonical id still enters the authenticated user's
	// namespace in multi-user mode; preserving mono ids must not bypass it.
	if got, ok := s.sessionFor(reqAs(&memory.User{ID: 42}), "prism-desktop-01234567-espace-de-2"); !ok || got != "u42-prism-desktop-01234567-espace-de" {
		t.Fatalf("multi-user id escaped its namespace: %q, %v", got, ok)
	}
}
