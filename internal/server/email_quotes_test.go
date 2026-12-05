package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	gomail "github.com/emersion/go-message/mail"
	"prism/internal/memory"
)

func TestEmailQuoteDraftPreservesOmittedFieldsAndAllowsExplicitRemoval(t *testing.T) {
	ms := securityStore(t)
	s := &Server{memStore: ms}
	a := &memory.User{ID: 91}
	b := &memory.User{ID: 92}
	cfg := `{"imap_host":"mail.example.test","smtp_host":"mail.example.test","user":"sender@example.test"}`
	for _, user := range []*memory.User{a, b} {
		if err := ms.ConfigScope(fmt.Sprintf("u%d", user.ID)).SetConfig(t.Context(), emailConfigKey, cfg); err != nil {
			t.Fatal(err)
		}
	}
	call := func(user *memory.User, method, path string, body any, code int) map[string]json.RawMessage {
		t.Helper()
		raw, _ := json.Marshal(body)
		w := httptest.NewRecorder()
		s.handleEmailDrafts(w, withUser(httptest.NewRequest(method, path, bytes.NewReader(raw)), user))
		if w.Code != code {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		result := map[string]json.RawMessage{}
		json.Unmarshal(w.Body.Bytes(), &result)
		return result
	}
	decode := func(result map[string]json.RawMessage) memory.EmailDraft {
		t.Helper()
		var d memory.EmailDraft
		if err := json.Unmarshal(result["draft"], &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	original := memory.EmailDraft{ClientID: "quoted-draft-token-01", To: "alice@example.test", Body: "Ma réponse", QuoteText: "De : Élodie\nOriginal à conserver", QuoteHTML: `<table><tr><td style="color:#123456" onclick="bad()">Original à conserver</td></tr></table><script>bad()</script>`, Attachments: []memory.EmailDraftAttachment{{Filename: "été.txt", ContentType: "text/plain", Data: []byte("résumé")}}}
	saved := decode(call(a, "POST", "/api/email/drafts", original, 200))
	if strings.Contains(saved.QuoteHTML, "onclick") || strings.Contains(saved.QuoteHTML, "script") || !strings.Contains(saved.QuoteHTML, "<table>") {
		t.Fatal("HTML not safely preserved", saved.QuoteHTML)
	}
	fresh := decode(call(a, "GET", fmt.Sprintf("/api/email/drafts?id=%d", saved.ID), nil, 200))
	if fresh.QuoteHTML != saved.QuoteHTML || fresh.QuoteText != original.QuoteText || fresh.Body != original.Body || len(fresh.Attachments) != 1 {
		t.Fatal("quoted snapshot did not survive reload")
	}
	call(b, "GET", fmt.Sprintf("/api/email/drafts?id=%d", saved.ID), nil, 404)
	patch := map[string]any{"id": saved.ID, "revision": saved.Revision, "to": original.To, "body": "Réponse révisée"}
	updated := decode(call(a, "POST", "/api/email/drafts", patch, 200))
	if updated.QuoteHTML != saved.QuoteHTML || updated.QuoteText != saved.QuoteText || updated.AttachmentCount != 1 {
		t.Fatal("answer-only edit dropped quote or attachments")
	}
	call(a, "POST", "/api/email/drafts", patch, 409)
	list := call(a, "GET", "/api/email/drafts", nil, 200)
	for _, heavy := range []string{"quote_text", "quote_html", "Original à conserver", "Réponse révisée", "résumé"} {
		if bytes.Contains(list["drafts"], []byte(heavy)) {
			t.Fatalf("draft list leaked heavy content %q", heavy)
		}
	}
	patch["revision"] = updated.Revision
	patch["quote_html"] = ""
	noHTML := decode(call(a, "POST", "/api/email/drafts", patch, 200))
	if noHTML.QuoteHTML != "" || noHTML.QuoteText != saved.QuoteText {
		t.Fatal("explicit HTML clearing lost the independent text quote")
	}
	patch["revision"] = noHTML.Revision
	delete(patch, "quote_html")
	patch["quote_text"] = ""
	cleared := decode(call(a, "POST", "/api/email/drafts", patch, 200))
	if cleared.QuoteHTML != "" || cleared.QuoteText != "" || cleared.AttachmentCount != 1 {
		t.Fatal("explicit quote removal not persisted")
	}
	for _, key := range []string{"quote_text", "quote_html"} {
		invalid := map[string]any{"client_id": "invalid-quote-token-01", "body": "answer", key: strings.Repeat("x", maxEmailText+1)}
		call(a, "POST", "/api/email/drafts", invalid, 400)
		invalid[key] = nil
		call(a, "POST", "/api/email/drafts", invalid, 400)
	}
}

func TestEmailQuoteDraftSendUsesSavedHTMLAndAllowsForwardWithoutAnswer(t *testing.T) {
	ms := securityStore(t)
	s := &Server{memStore: ms}
	port, messages, recipients := draftSMTPPeer(t, true)
	cfg := emailStoredConfig{IMAPHost: "imap.example.test", SMTPHost: "127.0.0.1", SMTPPort: port, User: "sender@example.test"}
	raw, _ := json.Marshal(cfg)
	if err := ms.SetConfig(t.Context(), emailConfigKey, string(raw)); err != nil {
		t.Fatal(err)
	}
	if err := ms.SetSecret(t.Context(), emailPasswordSecret, "fixture-only"); err != nil {
		t.Fatal(err)
	}
	original := memory.EmailDraft{ClientID: "quoted-forward-token-01", To: "alice@example.test", BCC: "blind@example.test", Subject: "Fwd: Réunion", QuoteText: "From: Élodie\nRéunion à Noël", QuoteHTML: `<table><tr><td>Réunion à Noël</td></tr></table><img src="https://example.test/logo.png">`, Attachments: []memory.EmailDraftAttachment{{Filename: "résumé.txt", ContentType: "text/plain", Data: []byte("été à Noël")}}}
	raw, _ = json.Marshal(original)
	w := httptest.NewRecorder()
	s.handleEmailDrafts(w, httptest.NewRequest("POST", "/api/email/drafts", bytes.NewReader(raw)))
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var saved struct{ Draft memory.EmailDraft }
	if err := json.Unmarshal(w.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	s.handleEmailSend(w, httptest.NewRequest("POST", "/api/email/send", strings.NewReader(fmt.Sprintf(`{"draft_id":%d,"draft_revision":%d,"quote_html":"UNSAVED HTML OVERRIDE","body":"UNSAVED ANSWER"}`, saved.Draft.ID, saved.Draft.Revision))))
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	wire := <-messages
	if strings.Contains(wire, "blind@example.test") || strings.Contains(wire, "UNSAVED") {
		t.Fatal("saved snapshot bypassed or Bcc leaked")
	}
	if len(<-recipients) != 2 {
		t.Fatal("Bcc envelope lost")
	}
	reader, err := gomail.CreateReader(strings.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	bodies := map[string]string{}
	files := 0
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(part.Body)
		if err != nil {
			t.Fatal(err)
		}
		switch h := part.Header.(type) {
		case *gomail.InlineHeader:
			ct, _, _ := h.ContentType()
			bodies[ct] = string(data)
		case *gomail.AttachmentHeader:
			files++
			if string(data) != "été à Noël" {
				t.Fatal("attachment changed")
			}
		}
	}
	if !strings.Contains(bodies["text/plain"], "Réunion à Noël") || strings.Contains(bodies["text/plain"], "\n> ") || !strings.Contains(bodies["text/html"], "<hr>") || !strings.Contains(bodies["text/html"], "<table>") || !strings.Contains(bodies["text/html"], "https://example.test/logo.png") || files != 1 {
		t.Fatal("quoted forward lost content", bodies, files)
	}
	if _, err := ms.GetEmailDraft(t.Context(), saved.Draft.ID); err == nil {
		t.Fatal("confirmed sent draft retained")
	}
}

func TestEmailQuoteSendRejectsEmptyAfterSanitizing(t *testing.T) {
	ms := securityStore(t)
	s := &Server{memStore: ms}
	config := `{"imap_host":"127.0.0.1","smtp_host":"127.0.0.1","smtp_port":1,"user":"sender@example.test"}`
	if err := ms.SetConfig(t.Context(), emailConfigKey, config); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		`{"to":"alice@example.test","body":"","quote_html":"<script>bad()</script>"}`,
		`{"to":"alice@example.test","body":"","quote_html":"<iframe src=\"https://example.test\"></iframe>"}`,
	} {
		response := httptest.NewRecorder()
		s.handleEmailSend(response, httptest.NewRequest("POST", "/api/email/send", strings.NewReader(raw)))
		if response.Code != 400 || !strings.Contains(response.Body.String(), "Message body is required") {
			t.Fatalf("empty active-only quote reached SMTP: %d %s", response.Code, response.Body.String())
		}
	}
}
