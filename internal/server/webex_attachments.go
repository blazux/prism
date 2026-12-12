package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path/filepath"
	"strings"
	"time"

	"prism/internal/workspace"
)

// Keep the final text together, then upload each add_attachment snapshot as a
// separate message to the same conversation, within Webex's 100 MB file limit.
func (c *webexChannel) sendResponse(ctx context.Context, roomID, session, text string, files responseAttachments) error {
	if err := c.checkResponseSession(session); err != nil {
		return err
	}
	if err := c.postMarkdown(ctx, roomID, text); err != nil {
		return err
	}
	var failures []error
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		if err := c.postAttachment(ctx, roomID, session, file); err != nil {
			failures = append(failures, fmt.Errorf("attachment %q: %w", file.Name, err))
		}
	}
	return errors.Join(failures...)
}

func (c *webexChannel) checkResponseSession(session string) error {
	if scope := groupScopeFromSessionID(session); scope != "" && scope != fmt.Sprintf("g%d", c.groupID) {
		return fmt.Errorf("response belongs to another Webex group")
	}
	return nil
}

func (c *webexChannel) postAttachment(ctx context.Context, roomID, session string, file responseAttachment) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("Webex delivery cancelled: %w", err)
	}
	if err := c.checkResponseSession(session); err != nil {
		return err
	}
	if strings.TrimSpace(roomID) == "" {
		return fmt.Errorf("Webex conversation required")
	}
	// This resolver accepts only the local immutable copies made by
	// add_attachment for this session, never an arbitrary URL or workspace path.
	path, name, err := responseAttachmentPath(session, file.URL)
	if err != nil {
		return err
	}
	f, err := workspace.Open(c.s.cfg.WorkspaceDir, path)
	if err != nil {
		return fmt.Errorf("could not open response attachment")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("response attachment is not a regular file")
	}
	if info.Size() > 100_000_000 {
		return fmt.Errorf("file exceeds Webex's 100 MB limit")
	}
	contentType := mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))
	if contentType == "" {
		head := make([]byte, 512)
		n, err := f.Read(head)
		if err != nil && err != io.EOF {
			return fmt.Errorf("could not read response attachment")
		}
		contentType = http.DetectContentType(head[:n])
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("could not read response attachment")
		}
	}
	token := c.token()
	if token == "" {
		return fmt.Errorf("webex not configured")
	}
	var framing bytes.Buffer
	writer := multipart.NewWriter(&framing)
	if err := writer.WriteField("roomId", roomID); err != nil {
		return err
	}
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "files", "filename": name}))
	header.Set("Content-Type", contentType)
	if _, err := writer.CreatePart(header); err != nil {
		return err
	}
	prefix := bytes.Clone(framing.Bytes())
	if err := writer.Close(); err != nil {
		return err
	}
	suffix := framing.Bytes()[len(prefix):]
	// Buffer only the multipart framing. The original bytes stream from the
	// confined file, with an explicit length and no temporary public URL.
	body := io.MultiReader(bytes.NewReader(prefix), io.LimitReader(f, info.Size()), bytes.NewReader(suffix))
	return webexPost(ctx, token, writer.FormDataContentType(), body, int64(len(prefix)+len(suffix))+info.Size())
}

func webexPost(ctx context.Context, token, contentType string, body io.Reader, size int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webexAPI+"/messages", body)
	if err != nil {
		return fmt.Errorf("invalid Webex delivery request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", contentType)
	req.ContentLength = size
	client := *http.DefaultClient
	client.Timeout = 2 * time.Minute
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("Webex delivery cancelled: %w", ctx.Err())
		}
		return fmt.Errorf("Webex delivery request failed")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("Webex rejected delivery (status %d)", resp.StatusCode)
	}
	return nil
}
