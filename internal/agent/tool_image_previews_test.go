package agent

import (
	"bytes"
	"encoding/base64"
	"net/url"
	"strings"
	"testing"

	"prism/internal/workspace"
)

func TestToolImagePreviewsUseSessionScopedImmutableURLs(t *testing.T) {
	const image = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC"
	original, _ := base64.StdEncoding.DecodeString(image)
	e := &ToolExecutor{workspaceDir: t.TempDir(), sessionID: "desktop-one"}
	urls, err := e.toolImagePreviewURLs([]string{image, image})
	if err != nil || len(urls) != 2 || urls[0] == urls[1] {
		t.Fatal("tool previews were not independently snapshotted", urls, err)
	}
	for _, value := range urls {
		u, err := url.Parse(value)
		if err != nil || u.Path != "/api/chat/attachment" || u.Query().Get("session") != e.sessionID || u.Query().Get("preview") != "1" || !strings.HasSuffix(u.Query().Get("name"), ".png") {
			t.Fatal("preview escaped its conversation or lost its format", value, err)
		}
		query := u.Query()
		path := AttachmentFilePath(e.sessionID, query.Get("id"), query.Get("name"))
		data, err := workspace.ReadFile(e.workspaceDir, path)
		if err != nil || !bytes.Equal(data, original) {
			t.Fatal("preview does not retain the tool's pixels", err)
		}
		other := AttachmentFilePath("web-workspace", query.Get("id"), query.Get("name"))
		if _, err := workspace.ReadFile(e.workspaceDir, other); err == nil {
			t.Fatal("another conversation could resolve the preview")
		}
		if strings.Contains(value, image) || len(value) > 256 {
			t.Fatal("preview URL retained inline pixel bytes")
		}
	}
	if _, err := e.toolImagePreviewURLs([]string{base64.StdEncoding.EncodeToString([]byte("not an image"))}); err == nil {
		t.Fatal("non-image was offered as an image preview")
	}
}
