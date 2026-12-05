package email

import (
	"bytes"
	"fmt"
	"html"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/textproto"
	"strings"

	"github.com/microcosm-cc/bluemonday"
)

// Build once, then share the immutable policy across requests. Style values are
// checked by bluemonday's CSS handlers; URL-bearing CSS properties are excluded.
var quotePolicy = func() *bluemonday.Policy {
	p := bluemonday.UGCPolicy()
	p.AllowRelativeURLs(false)
	p.RequireNoReferrerOnLinks(true)
	p.AddTargetBlankToFullyQualifiedLinks(true)
	p.AllowAttrs("style").Globally()
	p.AllowStyles(
		"color", "background-color", "font-family", "font-size", "font-style", "font-weight",
		"text-align", "text-decoration", "text-indent", "text-transform", "line-height", "letter-spacing",
		"white-space", "word-break", "word-wrap", "vertical-align",
		"width", "min-width", "max-width", "height", "min-height", "max-height",
		"margin", "margin-top", "margin-right", "margin-bottom", "margin-left",
		"padding", "padding-top", "padding-right", "padding-bottom", "padding-left",
		"border", "border-color", "border-style", "border-width", "border-collapse", "border-spacing", "border-radius",
		"border-top", "border-right", "border-bottom", "border-left",
	).Globally()
	return p
}()

// SanitizeQuoteHTML keeps passive mail formatting and ordinary HTTP(S) images,
// without scripts, forms, embedded documents or CSS that loads resources.
func SanitizeQuoteHTML(value string) string { return quotePolicy.Sanitize(value) }

func textHTML(value string) string {
	value = strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n")
	return strings.ReplaceAll(html.EscapeString(value), "\n", "<br>\n")
}

func quotedBodies(body, quoteText, quoteHTML string) (string, string) {
	quoteHTML = SanitizeQuoteHTML(quoteHTML)
	if strings.TrimSpace(quoteText) == "" && strings.TrimSpace(quoteHTML) != "" {
		quoteText = (Message{Body: quoteHTML, BodyIsHTML: true}).ReadableBody()
	}
	if strings.TrimSpace(quoteHTML) == "" {
		quoteHTML = textHTML(quoteText)
	}
	if strings.TrimSpace(quoteText) == "" && strings.TrimSpace(quoteHTML) == "" {
		return body, ""
	}
	plain := body
	if strings.TrimSpace(body) != "" {
		plain += "\n\n"
	}
	plain += "----------------------------------------\n\n" + quoteText
	rich := "<!doctype html><html><body>"
	if body != "" {
		rich += "<div>" + textHTML(body) + "</div>"
	}
	rich += "<hr><div>" + quoteHTML + "</div></body></html>"
	return plain, rich
}

// SendQuotedTo sends a saved reply/forward with a separately preserved original.
// Send and SendTo retain their exact plain-text contract for existing callers.
func (c Config) SendQuotedTo(to, cc, bcc, subject, body, quoteText, quoteHTML, inReplyTo string, atts []OutAttachment) error {
	if c.SMTPHost == "" {
		return fmt.Errorf("SMTP host not configured")
	}
	plain, rich := quotedBodies(body, quoteText, quoteHTML)
	from, rcpts, message, err := c.prepareMessageContent(to, cc, bcc, subject, plain, rich, inReplyTo, atts)
	if err != nil {
		return err
	}
	return c.sendPrepared(from, rcpts, message)
}

func alternativeBody(plain, rich string) ([]byte, string, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, part := range []struct{ media, content string }{{"text/plain", plain}, {"text/html", rich}} {
		header := textproto.MIMEHeader{"Content-Type": {part.media + "; charset=utf-8"}, "Content-Transfer-Encoding": {"quoted-printable"}}
		target, err := writer.CreatePart(header)
		if err != nil {
			return nil, "", err
		}
		encoded := quotedprintable.NewWriter(target)
		if _, err = io.WriteString(encoded, part.content); err != nil {
			return nil, "", err
		}
		if err = encoded.Close(); err != nil {
			return nil, "", err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return body.Bytes(), mime.FormatMediaType("multipart/alternative", map[string]string{"boundary": writer.Boundary()}), nil
}

func writeAlternativeMessage(target io.Writer, plain, rich string, atts []OutAttachment) error {
	alternative, contentType, err := alternativeBody(plain, rich)
	if err != nil {
		return err
	}
	if len(atts) == 0 {
		if _, err = fmt.Fprintf(target, "Content-Type: %s\r\n\r\n", contentType); err != nil {
			return err
		}
		_, err = target.Write(alternative)
		return err
	}
	// Keep attachments outside the text/html alternative, so both bodies refer to
	// the same files and Bcc remains exclusively in the SMTP envelope.
	var mixed bytes.Buffer
	writer := multipart.NewWriter(&mixed)
	part, err := writer.CreatePart(textproto.MIMEHeader{"Content-Type": {contentType}})
	if err != nil {
		return err
	}
	if _, err = part.Write(alternative); err != nil {
		return err
	}
	for _, attachment := range atts {
		ct := attachment.ContentType
		if ct == "" {
			ct = "application/octet-stream"
		}
		media, params, err := mime.ParseMediaType(ct)
		if err != nil {
			return fmt.Errorf("invalid attachment content type")
		}
		params["name"] = sanitizeHeaderVal(attachment.Filename)
		header := textproto.MIMEHeader{
			"Content-Type":              {mime.FormatMediaType(media, params)},
			"Content-Disposition":       {mime.FormatMediaType("attachment", map[string]string{"filename": sanitizeHeaderVal(attachment.Filename)})},
			"Content-Transfer-Encoding": {"base64"},
		}
		part, err := writer.CreatePart(header)
		if err != nil {
			return err
		}
		if _, err = io.WriteString(part, b64wrap(attachment.Data)); err != nil {
			return err
		}
	}
	if err = writer.Close(); err != nil {
		return err
	}
	if _, err = fmt.Fprintf(target, "Content-Type: %s\r\n\r\n", mime.FormatMediaType("multipart/mixed", map[string]string{"boundary": writer.Boundary()})); err != nil {
		return err
	}
	_, err = target.Write(mixed.Bytes())
	return err
}
