package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func chatFileUploadRequest(t *testing.T, name string, data []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/chat/upload", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func TestChatFileUploadAcceptsArbitraryFiles(t *testing.T) {
	text := "# Été — l’agent\r\n\tprint(\"déjà vu, ‘exact’ et ﬁ\")\r\n  fin\n"
	for _, tc := range []struct {
		name string
		data []byte
		text string
	}{
		{"notes.txt", []byte(text), text},
		{"script.py", []byte(text), text},
		{"source.c", []byte(text), text},
		{"README", []byte(text), text},
		{"archive.bin", []byte{0x50, 0x4b, 0, 0xff, 0x80}, ""},
		{"page.html", []byte("<html>é<script>code()</script></html>"), ""},
		{"invalid.docx", []byte("not a Word document"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{cfg: Config{WorkspaceDir: t.TempDir()}}
			w := httptest.NewRecorder()
			s.handleChatFileUpload(w, chatFileUploadRequest(t, tc.name, tc.data))
			if w.Code != http.StatusOK {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
			var a attachment
			if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
				t.Fatal(err)
			}
			if a.Name != tc.name || a.Text != tc.text || a.Path == "" {
				t.Fatalf("unexpected attachment: %+v", a)
			}
			got, err := s.readManagedFile(filepath.Join(s.cfg.WorkspaceDir, a.Path))
			if err != nil || !bytes.Equal(got, tc.data) {
				t.Fatalf("original bytes not preserved at %q: %v", a.Path, err)
			}
			if !strings.Contains(attachmentPreamble(a), a.Path) {
				t.Fatal("attachment preamble does not identify the saved file")
			}
		})
	}
}

func TestChatFileUploadRejectsFailedStorage(t *testing.T) {
	s := &Server{cfg: Config{WorkspaceDir: t.TempDir()}}
	if err := os.WriteFile(filepath.Join(s.cfg.WorkspaceDir, "uploads"), []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.handleChatFileUpload(w, chatFileUploadRequest(t, "notes.txt", []byte("hello")))
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "could not save file") {
		t.Fatalf("expected explicit storage error, got %d: %s", w.Code, w.Body.String())
	}
}

func TestIngestAttachmentKeepsOriginalWhenTemporaryStorageFails(t *testing.T) {
	s := &Server{cfg: Config{WorkspaceDir: t.TempDir()}}
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	data := []byte("document bytes")
	a := s.ingestAttachment(data, "document.pdf")
	if a.Path == "" || a.Text != "" {
		t.Fatalf("original must remain available despite extraction failure: %+v", a)
	}
	got, err := s.readManagedFile(filepath.Join(s.cfg.WorkspaceDir, a.Path))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("original document bytes not saved: %v", err)
	}
}

func TestIngestAttachmentStillExtractsStructuredDocuments(t *testing.T) {
	var data bytes.Buffer
	zw := zip.NewWriter(&data)
	part, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte(`<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Bonjour, déjà là.</w:t></w:r></w:p></w:body></w:document>`)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: Config{WorkspaceDir: t.TempDir()}}
	a := s.ingestAttachment(data.Bytes(), "document.docx")
	if a.Path == "" || strings.TrimSpace(a.Text) != "Bonjour, déjà là." {
		t.Fatalf("document extraction changed: %+v", a)
	}
}

func TestIngestAttachmentTruncatesAtUTF8Boundary(t *testing.T) {
	s := &Server{cfg: Config{WorkspaceDir: t.TempDir()}}
	text := strings.Repeat("a", attachmentMaxChars-1) + "été"
	a := s.ingestAttachment([]byte(text), "source.py")
	if !utf8.ValidString(a.Text) || !strings.HasPrefix(a.Text, strings.Repeat("a", attachmentMaxChars-1)+"\n[... truncated") {
		t.Fatal("truncation split a UTF-8 character")
	}
	got, err := s.readManagedFile(filepath.Join(s.cfg.WorkspaceDir, a.Path))
	if err != nil || string(got) != text {
		t.Fatalf("truncation must not change the original file: %v", err)
	}
}

func TestLooksBinaryChecksBeyondSampleBoundary(t *testing.T) {
	for _, text := range []string{strings.Repeat("a", 8192) + "\x00", strings.Repeat("a", 8192) + "\xff"} {
		if !looksBinary(text) {
			t.Fatal("binary bytes after the first 8 KiB must not be inlined")
		}
	}
}
