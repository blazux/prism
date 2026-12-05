package notes

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestVaultUnicodeTitlesKeepUsableJSONIDs(t *testing.T) {
	for _, title := range []string{
		strings.Repeat("a", 119) + "é",
		strings.Repeat("b", 118) + "€",
		strings.Repeat("c", 117) + "😀",
		strings.Repeat("é", 61),
	} {
		t.Run(title[len(title)-4:], func(t *testing.T) {
			p := &VaultProvider{Dir: t.TempDir()}
			id, err := p.Save(t.Context(), "", title, "Initial content", "")
			if err != nil {
				t.Fatal(err)
			}
			if !utf8.ValidString(id) || len(strings.TrimSuffix(id, ".md")) > 120 {
				t.Fatalf("invalid filename: %q", id)
			}
			items, err := p.List(t.Context())
			if err != nil || len(items) != 1 {
				t.Fatalf("list: %v, %v", items, err)
			}
			raw, err := json.Marshal(items[0])
			if err != nil {
				t.Fatal(err)
			}
			var received Item
			if err := json.Unmarshal(raw, &received); err != nil {
				t.Fatal(err)
			}
			if received.ID != id {
				t.Fatalf("JSON changed the file id: %q != %q", received.ID, id)
			}
			updated, err := p.Save(t.Context(), received.ID, title, "Updated content", "")
			if err != nil || updated != id {
				t.Fatalf("update using returned id: %q, %v", updated, err)
			}
		})
	}
}

func TestVaultSavesAndRenamesPreserveFilePermissions(t *testing.T) {
	for _, mode := range []os.FileMode{0600, 0640, 0644} {
		t.Run(mode.String(), func(t *testing.T) {
			p := &VaultProvider{Dir: t.TempDir()}
			id, err := p.Save(t.Context(), "", "Private note", "Original", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(p.Dir, id), mode); err != nil {
				t.Fatal(err)
			}
			for _, title := range []string{"Private note", "Renamed note"} {
				id, err = p.Save(t.Context(), id, title, "Content for "+title, "")
				if err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(filepath.Join(p.Dir, id))
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != mode {
					t.Fatalf("%s changed permissions: got %04o, want %04o", title, info.Mode().Perm(), mode)
				}
			}
			versions, err := p.History(t.Context(), id, "")
			if err != nil || len(versions) == 0 {
				t.Fatalf("history: %v, %v", versions, err)
			}
			id, err = p.Restore(t.Context(), id, versions[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(filepath.Join(p.Dir, id))
			if err != nil || info.Mode().Perm() != mode {
				t.Fatalf("restore changed permissions: %v, %v", info, err)
			}
		})
	}
}
