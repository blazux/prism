package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"prism/internal/memory"
)

func desktopSessionRequest(s *Server, u *memory.User, method, path, body string) *httptest.ResponseRecorder {
	r := withUser(httptest.NewRequest(method, path, strings.NewReader(body)), u)
	w := httptest.NewRecorder()
	if strings.HasPrefix(path, "/api/sessions/") {
		s.handleSessionByID(w, r)
	} else {
		s.handleSessions(w, r)
	}
	return w
}

func desktopSessionList(t *testing.T, s *Server, u *memory.User, query string) map[string]memory.Session {
	t.Helper()
	w := desktopSessionRequest(s, u, "GET", "/api/sessions"+query, "")
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	var data struct{ Sessions []memory.Session }
	if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	sessions := make(map[string]memory.Session)
	for _, session := range data.Sessions {
		sessions[session.ID] = session
	}
	return sessions
}

func TestDesktopSessionsHiddenWithoutChangingContent(t *testing.T) {
	for _, multi := range []bool{false, true} {
		t.Run(fmt.Sprintf("multi=%v", multi), func(t *testing.T) {
			ms := securityStore(t)
			u := serviceUser
			if multi {
				u = scopeFixtureUser(t, ms, "desktop-owner", memory.RoleMember)
			}
			s := &Server{memStore: ms, cfg: Config{MultiUser: multi, PluginDir: t.TempDir()}}
			// A user-created workspace with the old Desktop naming convention
			// remains visible: classification never depends on its name or id.
			web := desktopSessionRequest(s, u, "POST", "/api/sessions", `{"name":"Prism Desktop abcdef12 — Code"}`)
			if web.Code != http.StatusOK {
				t.Fatalf("create web: %d %s", web.Code, web.Body)
			}
			var legacy memory.Session
			if err := json.Unmarshal(web.Body.Bytes(), &legacy); err != nil {
				t.Fatal(err)
			}
			created := desktopSessionRequest(s, u, "POST", "/api/sessions", `{"name":"Prism Desktop abcdef12 — Code","surface":"desktop"}`)
			if created.Code != http.StatusOK {
				t.Fatalf("create desktop: %d %s", created.Code, created.Body)
			}
			var desktop memory.Session
			if err := json.Unmarshal(created.Body.Bytes(), &desktop); err != nil {
				t.Fatal(err)
			}
			if desktop.ID == legacy.ID || desktop.Surface != memory.SessionSurfaceDesktop {
				t.Fatalf("wrong Desktop metadata: %+v", desktop)
			}
			allBefore := desktopSessionList(t, s, u, "?includeSystem=1")
			before := allBefore[desktop.ID]
			if _, ok := desktopSessionList(t, s, u, "")[desktop.ID]; ok {
				t.Fatal("Desktop conversation appeared as a web workspace")
			}
			if _, ok := desktopSessionList(t, s, u, "")[legacy.ID]; !ok {
				t.Fatal("ordinary similarly named workspace hidden")
			}
			// Existing Desktop links can migrate in place; no directory or
			// conversation needs to be copied, renamed, or deleted.
			if _, err := ms.AppendMessage(t.Context(), legacy.ID, "user", "Un historique préservé.", nil); err != nil {
				t.Fatal(err)
			}
			if err := ms.SetConfig(t.Context(), "conversation_summary_"+legacy.ID, "Résumé préservé"); err != nil {
				t.Fatal(err)
			}
			widget := filepath.Join(s.cfg.PluginDir, legacy.ID, "widget.html")
			if err := os.WriteFile(widget, []byte("<p>Widget préservé</p>"), 0600); err != nil {
				t.Fatal(err)
			}
			legacyBefore := allBefore[legacy.ID]
			for i := 0; i < 2; i++ {
				patch := desktopSessionRequest(s, u, "PATCH", "/api/sessions/"+legacy.ID, `{"surface":"desktop"}`)
				if patch.Code != http.StatusOK {
					t.Fatalf("mark legacy: %d %s", patch.Code, patch.Body)
				}
			}
			if _, ok := desktopSessionList(t, s, u, "")[legacy.ID]; ok {
				t.Fatal("marked existing conversation remains visible")
			}
			all := desktopSessionList(t, s, u, "?includeSystem=1")
			if len(all) != len(allBefore) || all[legacy.ID].Name != legacyBefore.Name || !all[legacy.ID].CreatedAt.Equal(legacyBefore.CreatedAt) || all[legacy.ID].Surface != "desktop" || all[desktop.ID] != before {
				t.Fatalf("metadata migration changed conversation identity: %#v", all)
			}
			if history, err := ms.LoadHistory(t.Context(), legacy.ID); err != nil || len(history) != 1 || history[0].Content != "Un historique préservé." {
				t.Fatal("history changed", history, err)
			}
			if ms.GetSummary(t.Context(), legacy.ID) != "Résumé préservé" {
				t.Fatal("summary changed")
			}
			if data, err := os.ReadFile(widget); err != nil || string(data) != "<p>Widget préservé</p>" {
				t.Fatal("widget changed", err)
			}
			if owner, exists, err := ms.SessionOwner(t.Context(), legacy.ID); err != nil || !exists || (multi && (owner == nil || *owner != u.ID)) || (!multi && owner != nil) {
				t.Fatal("owner changed", owner, exists, err)
			}
			// Normal renames and automatic ensure/upsert paths keep the marker.
			if err := ms.EnsureSession(t.Context(), legacy.ID, "Ignore", ownerPtr(u)); err != nil {
				t.Fatal(err)
			}
			if err := ms.UpsertSession(t.Context(), legacy.ID, "Renamed", ownerPtr(u)); err != nil {
				t.Fatal(err)
			}
			rename := desktopSessionRequest(s, u, "PATCH", "/api/sessions/"+legacy.ID, `{"name":"Renamed again"}`)
			if rename.Code != http.StatusOK || desktopSessionList(t, s, u, "?includeSystem=1")[legacy.ID].Surface != "desktop" {
				t.Fatal("rename reset Desktop marker", rename.Code, rename.Body)
			}
		})
	}
}

func TestDesktopSessionMetadataRejectsInvalidOrForeignChanges(t *testing.T) {
	ms := securityStore(t)
	u := scopeFixtureUser(t, ms, "desktop-a", memory.RoleMember)
	other := scopeFixtureUser(t, ms, "desktop-b", memory.RoleMember)
	s := &Server{memStore: ms, cfg: Config{MultiUser: true, PluginDir: t.TempDir()}}
	owned := fmt.Sprintf("u%d-private", u.ID)
	foreign := fmt.Sprintf("u%d-private", other.ID)
	// An inconsistent namespace must not bypass the actual stored owner.
	conflict := fmt.Sprintf("u%d-conflict", u.ID)
	for _, row := range []struct {
		id    string
		owner *int64
	}{{owned, &u.ID}, {foreign, &other.ID}, {conflict, &other.ID}} {
		if err := ms.EnsureSession(t.Context(), row.id, "Private", row.owner); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		method, path, body string
		status             int
	}{
		{"POST", "/api/sessions", `{"name":"Bad","surface":"typo"}`, 400},
		{"POST", "/api/sessions", `{"name":"Bad","surface":""}`, 400},
		{"POST", "/api/sessions", `{"name":"Bad","surface":null}`, 400},
		{"POST", "/api/sessions", `{"name":"Bad","surface":12}`, 400},
		{"POST", "/api/sessions", `{"name":"Bad","surface":{}}`, 400},
		{"PATCH", "/api/sessions/" + owned, `{"surface":"typo"}`, 400},
		{"PATCH", "/api/sessions/" + owned, `{"surface":""}`, 400},
		{"PATCH", "/api/sessions/" + owned, `{"name":"Invalid","surface":null}`, 400},
		{"PATCH", "/api/sessions/" + owned, `{"name":"Invalid","surface":true}`, 400},
		{"PATCH", "/api/sessions/" + owned, `{}`, 400},
		{"PATCH", "/api/sessions/" + owned, `{"name":"","surface":"desktop"}`, 400},
		{"PATCH", "/api/sessions/" + foreign, `{"surface":"desktop"}`, 403},
		{"PATCH", "/api/sessions/" + conflict, `{"surface":"desktop"}`, 404},
		{"PATCH", "/api/sessions/missing", `{"surface":"desktop"}`, 404},
	}
	for _, tc := range cases {
		w := desktopSessionRequest(s, u, tc.method, tc.path, tc.body)
		if w.Code != tc.status {
			t.Fatalf("%s %s %s: %d %s", tc.method, tc.path, tc.body, w.Code, w.Body)
		}
	}
	all, err := ms.ListSessions(t.Context(), nil)
	if err != nil || len(all) != 4 {
		t.Fatal("invalid requests created a conversation", all, err)
	}
	for _, row := range all {
		if row.Surface != memory.SessionSurfaceWeb {
			t.Fatalf("invalid request changed conversation: %+v", row)
		}
	}
	otherRows := desktopSessionList(t, s, other, "?includeSystem=1")
	if _, ok := otherRows[owned]; ok {
		t.Fatal("includeSystem leaked another user's conversations")
	}
}

func TestDesktopMonoSuffixedSessionMetadata(t *testing.T) {
	ms := securityStore(t)
	s := &Server{memStore: ms, cfg: Config{PluginDir: t.TempDir()}}
	base := "prism-desktop-01234567-espace-de"
	id := base + "-2"
	for _, sessionID := range []string{base, id} {
		if err := ms.EnsureSession(t.Context(), sessionID, sessionID, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := ms.AppendMessage(t.Context(), sessionID, "user", "History for "+sessionID, nil); err != nil {
			t.Fatal(err)
		}
	}
	patch := desktopSessionRequest(s, serviceUser, "PATCH", "/api/sessions/"+id, `{"surface":"desktop"}`)
	if patch.Code != http.StatusOK {
		t.Fatal(patch.Code, patch.Body)
	}
	all := desktopSessionList(t, s, serviceUser, "?includeSystem=1")
	if all[base].Surface != "web" || all[id].Surface != "desktop" {
		t.Fatal("suffixed id was aliased to another conversation", all)
	}
	for _, sessionID := range []string{base, id} {
		if history, err := ms.LoadHistory(t.Context(), sessionID); err != nil || len(history) != 1 || history[0].Content != "History for "+sessionID {
			t.Fatal("history changed", history, err)
		}
	}
}
