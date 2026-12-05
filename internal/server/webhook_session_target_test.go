package server

import (
	"fmt"
	"testing"

	"prism/internal/memory"
)

func TestWebhookToolKeepsCanonicalSessionTargetsAndOwnerScope(t *testing.T) {
	ms := securityStore(t)
	s := &Server{memStore: ms}
	for _, tc := range []struct {
		scope, target string
		u             *memory.User
	}{
		{"global", "prism-desktop-01234567-espace-de-2", serviceUser},
		{"u42", "u42-prism-desktop-01234567-espace-de-3", &memory.User{ID: 42}},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			tool := s.webhookTool(ms, tc.scope)
			if _, err := tool(t.Context(), map[string]any{"action": "add", "name": "Synthetic hook", "session": tc.target}); err != nil {
				t.Fatal(err)
			}
			rows, err := ms.WebhookList(t.Context(), tc.scope)
			if err != nil || len(rows) != 1 {
				t.Fatal("could not find created webhook", err)
			}
			expected, ok := s.sessionFor(reqAs(tc.u), tc.target)
			if !ok || rows[0].SessionID != expected || expected != tc.target {
				t.Fatalf("target changed: stored=%q expected=%q", rows[0].SessionID, tc.target)
			}
			updated := tc.target + "-4"
			if _, err := tool(t.Context(), map[string]any{"action": "update", "id": rows[0].ID, "session": updated}); err != nil {
				t.Fatal(err)
			}
			rows, _ = ms.WebhookList(t.Context(), tc.scope)
			if rows[0].SessionID != updated {
				t.Fatalf("updated target changed: %q", rows[0].SessionID)
			}
			if tc.scope != "global" {
				foreign := "u43-prism-desktop-01234567-espace-de-2"
				for _, action := range []string{"add", "update"} {
					_, err := tool(t.Context(), map[string]any{"action": action, "id": rows[0].ID, "name": "Foreign hook", "session": foreign})
					if err == nil {
						t.Fatal(fmt.Sprintf("%s accepted another user's target", action))
					}
				}
				rows, _ = ms.WebhookList(t.Context(), tc.scope)
				if len(rows) != 1 || rows[0].SessionID != updated {
					t.Fatal("rejected target changed existing webhook")
				}
			}
		})
	}
}
