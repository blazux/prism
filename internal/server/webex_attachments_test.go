package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"prism/internal/agent"
	"prism/internal/workspace"
)

type webexTestTransport func(*http.Request) (*http.Response, error)

func (f webexTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Every Webex request goes to this fixture. Unexpected external traffic is
// rejected, so a failed assertion can never send a real message or attachment.
func webexTestAPI(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	host := httptest.NewServer(handler)
	t.Cleanup(host.Close)
	base, _ := url.Parse(host.URL)
	original := http.DefaultClient
	transport := original.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client := *original
	client.Transport = webexTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "webexapis.com" {
			r = r.Clone(r.Context())
			u := *r.URL
			u.Scheme, u.Host = base.Scheme, base.Host
			r.URL = &u
		} else if r.URL.Hostname() != "127.0.0.1" && r.URL.Hostname() != "localhost" {
			return nil, fmt.Errorf("unexpected external request")
		}
		return transport.RoundTrip(r)
	})
	http.DefaultClient = &client
	t.Cleanup(func() { http.DefaultClient = original })
}

func webexFixtureChannel(t *testing.T) (*Server, *webexChannel, string) {
	t.Helper()
	ms := securityStore(t)
	g, err := ms.CreateGroup(t.Context(), "Webex attachments")
	if err != nil {
		t.Fatal(err)
	}
	if err := ms.SetSecret(t.Context(), webexKey(webexTokenSecret, g.ID), "fixture-webex-token"); err != nil {
		t.Fatal(err)
	}
	if err := ms.SetConfig(t.Context(), webexKey(webexOwnerRoomKey, g.ID), "announcement-room"); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: Config{WorkspaceDir: t.TempDir(), MultiUser: true}, memStore: ms}
	c := &webexChannel{s: s, groupID: g.ID}
	s.channels = map[string]Channel{"webex": &webexManager{s: s}}
	return s, c, fmt.Sprintf("webex-g%d-source-room", g.ID)
}

func webexFixtureAttachment(t *testing.T, s *Server, session, name string, data []byte) responseAttachment {
	t.Helper()
	id := strings.Repeat("a", 32)
	if err := workspace.WriteFile(s.cfg.WorkspaceDir, agent.AttachmentFilePath(session, id, name), data); err != nil {
		t.Fatal(err)
	}
	q := url.Values{"session": {session}, "id": {id}, "name": {name}}
	return responseAttachment{Name: name, URL: "/api/chat/attachment?" + q.Encode()}
}

type webexFixturePost struct {
	Room, Text, Name, MIME string
	Data                   []byte
}

func readWebexFixturePost(t *testing.T, r *http.Request) webexFixturePost {
	t.Helper()
	if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" || r.Header.Get("Authorization") != "Bearer fixture-webex-token" {
		t.Errorf("unexpected Webex request: %s %s", r.Method, r.URL.Path)
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var body struct {
			Room string `json:"roomId"`
			Text string `json:"markdown"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		return webexFixturePost{Room: body.Room, Text: body.Text}
	}
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		t.Error(err)
		return webexFixturePost{}
	}
	defer r.MultipartForm.RemoveAll()
	f, header, err := r.FormFile("files")
	if err != nil {
		t.Error(err)
		return webexFixturePost{}
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		t.Error(err)
	}
	if len(r.MultipartForm.File["files"]) != 1 || r.ContentLength <= int64(len(data)) {
		t.Error("expected one streamed attachment with an explicit multipart length")
	}
	return webexFixturePost{Room: r.FormValue("roomId"), Name: header.Filename, MIME: header.Header.Get("Content-Type"), Data: data}
}

func TestWebexAttachmentsKeepTextNamesBytesAndMultipartBoundaries(t *testing.T) {
	s, c, session := webexFixtureChannel(t)
	png, _ := base64.StdEncoding.DecodeString(chatTestPNG)
	name := "rapport & résumé.txt"
	report := []byte("L’été — déjà prêt.\r\n\tfin\n")
	files := responseAttachments{
		webexFixtureAttachment(t, s, session, name, report),
		webexFixtureAttachment(t, s, session, "image.png", png),
	}
	var mu sync.Mutex
	var posts []webexFixturePost
	webexTestAPI(t, func(w http.ResponseWriter, r *http.Request) {
		post := readWebexFixturePost(t, r)
		mu.Lock()
		posts = append(posts, post)
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{}`)
	})
	// Splitting a long final answer must not multiply its attached files.
	text := strings.Repeat("é", webexMsgMax+3)
	if err := c.sendResponse(t.Context(), "reply-room", session, text, files); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(posts) != 4 || posts[0].Text+posts[1].Text != text {
		t.Fatalf("expected two text chunks and two files, got %+v", posts)
	}
	for _, post := range posts {
		if post.Room != "reply-room" {
			t.Fatal("reply delivered to another space", post.Room)
		}
	}
	if posts[2].Name != name || !bytes.Equal(posts[2].Data, report) || posts[3].Name != "image.png" || !bytes.Equal(posts[3].Data, png) {
		t.Fatal("attachment names or original bytes were changed")
	}
	if posts[2].MIME == "" || !strings.HasPrefix(posts[3].MIME, "image/png") {
		t.Fatalf("missing or incorrect file MIME types: %q, %q", posts[2].MIME, posts[3].MIME)
	}
}

func TestWebexAttachmentsOnlyAndTextOnlyReplies(t *testing.T) {
	s, c, session := webexFixtureChannel(t)
	file := webexFixtureAttachment(t, s, session, "readme", []byte("plain text"))
	var mu sync.Mutex
	var posts []webexFixturePost
	webexTestAPI(t, func(w http.ResponseWriter, r *http.Request) {
		post := readWebexFixturePost(t, r)
		mu.Lock()
		posts = append(posts, post)
		mu.Unlock()
		fmt.Fprint(w, `{}`)
	})
	if err := c.sendResponse(t.Context(), "reply-room", session, "", responseAttachments{file}); err != nil {
		t.Fatal(err)
	}
	if err := c.sendResponse(t.Context(), "reply-room", session, "Text only", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(posts) != 2 || posts[0].Name != "readme" || posts[0].Text != "" || posts[1].Text != "Text only" || posts[1].Name != "" {
		t.Fatalf("attachment-only response gained filler text, or ordinary delivery changed: %+v", posts)
	}
}

func TestWebexAttachmentsRejectForeignMissingAndUnsafeSnapshots(t *testing.T) {
	s, c, session := webexFixtureChannel(t)
	file := webexFixtureAttachment(t, s, session, "private.txt", []byte("private"))
	calls := 0
	webexTestAPI(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		fmt.Fprint(w, `{}`)
	})
	foreign := fmt.Sprintf("webex-g%d-other-room", c.groupID+1)
	for _, raw := range []string{
		strings.Replace(file.URL, url.QueryEscape(session), url.QueryEscape(foreign), 1),
		strings.Replace(file.URL, "source-room", "another-room", 1),
		"https://outside.example" + file.URL,
		"//outside.example" + file.URL,
		"/workspace/private.txt",
		"/api/chat/attachment?session=" + url.QueryEscape(session) + "&id=bad&name=private.txt",
		strings.Replace(file.URL, "private.txt", "..%2Fprivate.txt", 1),
		strings.Replace(file.URL, "private.txt", "%00", 1),
	} {
		if err := c.postAttachment(t.Context(), "reply-room", session, responseAttachment{URL: raw}); err == nil {
			t.Errorf("invalid snapshot reference accepted: %s", raw)
		}
	}
	// Even an otherwise valid snapshot cannot be sent by another group's bot.
	other := webexFixtureAttachment(t, s, foreign, "other.txt", []byte("other group"))
	if err := c.sendResponse(t.Context(), "reply-room", foreign, "", responseAttachments{other}); err == nil {
		t.Error("a foreign group session was delivered by this bot")
	}
	if err := c.postAttachment(t.Context(), "reply-room", foreign, other); err == nil {
		t.Error("a foreign group snapshot was uploaded by this bot")
	}
	path, _, _ := responseAttachmentPath(session, file.URL)
	full := filepath.Join(s.cfg.WorkspaceDir, path)
	if err := os.Remove(full); err != nil {
		t.Fatal(err)
	}
	if err := c.postAttachment(t.Context(), "reply-room", session, file); err == nil {
		t.Error("missing snapshot accepted")
	}
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("must not leave the workspace"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, full); err != nil {
		t.Fatal(err)
	}
	if err := c.postAttachment(t.Context(), "reply-room", session, file); err == nil {
		t.Error("snapshot symlink escaped the workspace")
	}
	if err := os.Remove(full); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(full, 0700); err != nil {
		t.Fatal(err)
	}
	if err := c.postAttachment(t.Context(), "reply-room", session, file); err == nil {
		t.Error("directory snapshot accepted")
	}
	if calls != 0 {
		t.Fatal("invalid files reached the Webex API")
	}
}

func TestWebexAttachmentRejectsOversizedFileBeforeUploading(t *testing.T) {
	s, c, session := webexFixtureChannel(t)
	file := webexFixtureAttachment(t, s, session, "large.bin", []byte("small"))
	path, _, _ := responseAttachmentPath(session, file.URL)
	if err := os.Truncate(filepath.Join(s.cfg.WorkspaceDir, path), 100_000_001); err != nil {
		t.Fatal(err)
	}
	calls := 0
	webexTestAPI(t, func(w http.ResponseWriter, r *http.Request) { calls++ })
	if err := c.postAttachment(t.Context(), "reply-room", session, file); err == nil {
		t.Fatal("file exceeding Webex's 100 MB limit accepted")
	}
	if calls != 0 {
		t.Fatal("oversized file was uploaded")
	}
}

func TestWebexAttachmentFailureIsReportedWithoutLosingOtherFiles(t *testing.T) {
	s, c, session := webexFixtureChannel(t)
	first := webexFixtureAttachment(t, s, session, "first.txt", []byte("first"))
	second := webexFixtureAttachment(t, s, session, "second.txt", []byte("second"))
	var mu sync.Mutex
	var names []string
	webexTestAPI(t, func(w http.ResponseWriter, r *http.Request) {
		post := readWebexFixturePost(t, r)
		mu.Lock()
		names = append(names, post.Name)
		mu.Unlock()
		if post.Name == "first.txt" {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"fixture-webex-token must not appear in the error"}`)
			return
		}
		fmt.Fprint(w, `{}`)
	})
	err := c.sendResponse(t.Context(), "reply-room", session, "Files", responseAttachments{first, second})
	if err == nil || strings.Contains(err.Error(), "fixture-webex-token") {
		t.Fatalf("API failure lost or secret response leaked: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(names, ",") != ",first.txt,second.txt" {
		t.Fatal("successful files were skipped or retried after a partial failure", names)
	}
}

func TestWebexAttachmentRejectsRedirectsAndCancelledRequests(t *testing.T) {
	s, c, session := webexFixtureChannel(t)
	file := webexFixtureAttachment(t, s, session, "file.txt", []byte("private bytes"))
	var mu sync.Mutex
	calls, redirected := 0, 0
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		redirected++
		mu.Unlock()
		fmt.Fprint(w, `{}`)
	}))
	defer outside.Close()
	webexTestAPI(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Location", outside.URL+"/private")
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	if err := c.postAttachment(t.Context(), "reply-room", session, file); err == nil {
		t.Fatal("redirect accepted as successful upload")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.postAttachment(ctx, "reply-room", session, file); err == nil {
		t.Fatal("cancelled upload reported success")
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 || redirected != 0 {
		t.Fatalf("redirect or cancellation caused another upload: %d Webex and %d redirected calls", calls, redirected)
	}
}

func TestWebexTextDeliveryFailureDoesNotUploadAttachments(t *testing.T) {
	s, c, session := webexFixtureChannel(t)
	file := webexFixtureAttachment(t, s, session, "file.txt", []byte("private bytes"))
	var mu sync.Mutex
	var posts []webexFixturePost
	webexTestAPI(t, func(w http.ResponseWriter, r *http.Request) {
		post := readWebexFixturePost(t, r)
		mu.Lock()
		posts = append(posts, post)
		mu.Unlock()
		w.WriteHeader(http.StatusBadGateway)
	})
	if err := c.sendResponse(t.Context(), "reply-room", session, "Files", responseAttachments{file}); err == nil {
		t.Fatal("text delivery failure reported success")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(posts) != 1 || posts[0].Name != "" {
		t.Fatal("attachments were uploaded despite failed text delivery")
	}
}
