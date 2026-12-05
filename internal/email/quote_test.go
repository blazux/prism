package email

import (
	"bytes"
	"io"
	"mime"
	"mime/multipart"
	stdmail "net/mail"
	"strings"
	"testing"

	gomail "github.com/emersion/go-message/mail"
)

func TestQuoteHTMLPreservesPassiveMailFormatting(t *testing.T) {
	raw := `<html><head><style>@import url(https://bad.example/style)</style></head><body><table style="border-collapse:collapse;width:100%"><tr><td style="color:#123456;background-color:#ffffff;padding:12px;font-weight:bold">Réunion à Noël</td></tr></table><ol><li>Déjà prêt</li></ol><a href="https://example.test/mail">Details</a><img src="https://example.test/logo.png" width="120" alt="Logo"><p style="background-image:url(https://bad.example/track);border-image:url(https://bad.example/x);font-size:14px">Text</p><script>badscript()</script><iframe src="https://bad.example"></iframe><form action="https://bad.example"><input name="password"></form><a href="javascript:bad()" onclick="bad()">unsafe</a><img src="javascript:bad()" onerror="bad()"><svg onload="bad()"></svg></body></html>`
	got := SanitizeQuoteHTML(raw)
	for _, want := range []string{"<table", "<ol>", "Réunion à Noël", "Déjà prêt", "color: #123456", "padding: 12px", "font-weight: bold", "font-size: 14px", "https://example.test/mail", "https://example.test/logo.png"} {
		if !strings.Contains(got, want) {
			t.Errorf("lost passive formatting %q: %s", want, got)
		}
	}
	for _, bad := range []string{"<script", "<style", "@import", "<iframe", "<form", "<input", "javascript:", "onclick", "onerror", "onload", "background-image", "border-image", "bad.example"} {
		if strings.Contains(strings.ToLower(got), bad) {
			t.Errorf("active content survived %q: %s", bad, got)
		}
	}
	if second := SanitizeQuoteHTML(got); second != got {
		t.Fatalf("non-idempotent quote sanitization: %s -> %s", got, second)
	}
}

func TestQuotedMessageAlternativesAndAttachments(t *testing.T) {
	for _, attached := range []bool{false, true} {
		t.Run(map[bool]string{false: "alternative", true: "mixed"}[attached], func(t *testing.T) {
			c := Config{User: "sender@example.test", SMTPHost: "smtp.example.test"}
			answer := "Merci, c'est confirmé.\n<Ne pas interpréter> 🙂"
			original := "From: Élodie\nRéunion à Noël — été"
			plain, rich := quotedBodies(answer, original, `<table><tr><td style="color:#123456">Réunion à Noël — été</td></tr></table><script>no()</script>`)
			atts := []OutAttachment(nil)
			attachment := []byte{0, 1, 2, 255, 'é'}
			if attached {
				atts = []OutAttachment{{Filename: "résumé.bin", ContentType: "application/octet-stream", Data: attachment}}
			}
			_, rcpts, wire, err := c.prepareMessageContent("alice@example.test", "copy@example.test", "blind@example.test", "Réponse à Noël", plain, rich, "<original@example.test>", atts)
			if err != nil {
				t.Fatal(err)
			}
			if len(rcpts) != 3 || bytes.Contains(wire, []byte("blind@example.test")) {
				t.Fatal("Bcc envelope/header separation lost")
			}
			parsed, err := stdmail.ReadMessage(bytes.NewReader(wire))
			if err != nil {
				t.Fatal(err)
			}
			if parsed.Header.Get("In-Reply-To") != "<original@example.test>" || parsed.Header.Get("References") != "<original@example.test>" {
				t.Fatal("reply threading lost")
			}
			top, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
			if err != nil {
				t.Fatal(err)
			}
			expected := "multipart/alternative"
			if attached {
				expected = "multipart/mixed"
			}
			if top != expected {
				t.Fatalf("MIME root %s", top)
			}
			if attached {
				first, err := multipart.NewReader(parsed.Body, params["boundary"]).NextPart()
				if err != nil {
					t.Fatal(err)
				}
				media, _, _ := mime.ParseMediaType(first.Header.Get("Content-Type"))
				if media != "multipart/alternative" {
					t.Fatalf("missing nested alternative: %s", media)
				}
			}
			reader, err := gomail.CreateReader(bytes.NewReader(wire))
			if err != nil {
				t.Fatal(err)
			}
			bodies := map[string]string{}
			var files [][]byte
			for {
				p, err := reader.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(p.Body)
				if err != nil {
					t.Fatal(err)
				}
				switch h := p.Header.(type) {
				case *gomail.InlineHeader:
					ct, _, _ := h.ContentType()
					bodies[ct] = string(data)
				case *gomail.AttachmentHeader:
					files = append(files, data)
					name, _ := h.Filename()
					if name != "résumé.bin" {
						t.Fatal(name)
					}
				}
			}
			if !strings.Contains(strings.ReplaceAll(bodies["text/plain"], "\r\n", "\n"), answer) || !strings.Contains(strings.ReplaceAll(bodies["text/plain"], "\r\n", "\n"), original) || strings.Contains(bodies["text/plain"], "\n> ") {
				t.Fatalf("bad text fallback: %q", bodies["text/plain"])
			}
			if !strings.Contains(bodies["text/html"], "<hr>") || !strings.Contains(bodies["text/html"], "&lt;Ne pas interpréter&gt;") || !strings.Contains(bodies["text/html"], "<table>") || strings.Contains(bodies["text/html"], "<script") {
				t.Fatalf("bad rich body: %s", bodies["text/html"])
			}
			if attached && (len(files) != 1 || !bytes.Equal(files[0], attachment)) {
				t.Fatalf("attachment bytes changed: %v", files)
			}
			if !attached && len(files) != 0 {
				t.Fatal("unexpected file")
			}
		})
	}
}

func TestQuotedHTMLOnlyAndLegacyPlainBodies(t *testing.T) {
	plain, rich := quotedBodies("", "", `<p>Déjà confirmé</p>`)
	if !strings.Contains(plain, "Déjà confirmé") || !strings.Contains(rich, "<hr>") {
		t.Fatal(plain, rich)
	}
	plain, rich = quotedBodies("Literal <b>text</b>", "", "")
	if plain != "Literal <b>text</b>" || rich != "" {
		t.Fatal("legacy body changed")
	}
	c := Config{User: "sender@example.test", SMTPHost: "smtp.example.test"}
	_, _, wire, err := c.prepareMessage("alice@example.test", "", "", "Subject", plain, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := stdmail.ReadMessage(bytes.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatal("legacy plain became HTML")
	}
	body, _ := io.ReadAll(parsed.Body)
	if string(body) != plain {
		t.Fatal("legacy body is not exact")
	}
}

func TestParseBodyRetainsHTMLAlternativeWithoutChangingPreferredBody(t *testing.T) {
	source := "Content-Type: multipart/alternative; boundary=example\r\n\r\n--example\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nRésumé texte\r\n--example\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<table><tr><td>Résumé HTML</td></tr></table>\r\n--example--\r\n"
	body, _, isHTML, rich := parseBodyAlternatives([]byte(source))
	if strings.TrimSpace(body) != "Résumé texte" || isHTML || !strings.Contains(rich, "<table>") {
		t.Fatal(body, isHTML, rich)
	}
	body, _, isHTML, rich = parseBodyAlternatives([]byte("Content-Type: text/html; charset=utf-8\r\n\r\n<p>été</p>"))
	if body != "<p>été</p>" || rich != body || !isHTML {
		t.Fatal(body, isHTML, rich)
	}
	body, _, isHTML, rich = parseBodyAlternatives([]byte("Content-Type: text/plain; charset=utf-8\r\n\r\nLiteral <b>texte</b>"))
	if body != "Literal <b>texte</b>" || rich != "" || isHTML {
		t.Fatal(body, isHTML, rich)
	}
}

func TestQuoteHTMLRejectsEncodedActiveURLsAndCSS(t *testing.T) {
	for _, raw := range []string{
		`<a href="jav&#x61;script:alert(1)">link</a><img src="data:image/svg+xml,bad">`,
		`<p style="color:expression(alert(1));background-image:u\72l(https://bad.example/pixel);font-family:url(https://bad.example/font)">Keep text</p>`,
		`<svg><a href="https://bad.example/evil"><script>bad()</script></a></svg><math><mtext><img src=x onerror=bad()></mtext></math>`,
		`<iframe srcdoc="&lt;script&gt;bad()&lt;/script&gt;"></iframe><object data="https://bad.example"></object><embed src="https://bad.example">`,
	} {
		got := strings.ToLower(SanitizeQuoteHTML(raw))
		for _, bad := range []string{"javascript:", "data:", "expression(", "url(", "background-image", "<svg", "<math", "<script", "<iframe", "<object", "<embed", "onerror", "bad.example/font", "bad.example/pixel"} {
			if strings.Contains(got, bad) {
				t.Fatalf("active content %q survived: %s", bad, got)
			}
		}
	}
}
