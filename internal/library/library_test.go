package library

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"comic-opds/internal/config"
)

func TestResolvePathTraversalBlocked(t *testing.T) {
	rootDir := t.TempDir()
	subDir := filepath.Join(rootDir, "Series A")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	roots := []config.Root{{Name: "Comics", Path: rootDir}}

	// Valid path resolves cleanly.
	validID := EncodeID("Comics", "Series A")
	rp, err := Resolve(roots, validID)
	if err != nil {
		t.Fatalf("Resolve valid failed: %v", err)
	}
	if rp.FullPath != subDir {
		t.Fatalf("got %q, want %q", rp.FullPath, subDir)
	}

	// Raw attacker-crafted traversal tokens must be rejected with ErrPathEscape.
	badTokens := []string{
		base64.RawURLEncoding.EncodeToString([]byte("Comics\x00../etc/passwd")),
		base64.RawURLEncoding.EncodeToString([]byte("Comics\x00Series A/../../etc/passwd")),
		base64.RawURLEncoding.EncodeToString([]byte("Comics\x00/etc/passwd")),
	}
	for _, tok := range badTokens {
		if _, err := Resolve(roots, tok); !errors.Is(err, ErrPathEscape) {
			t.Errorf("token %q: expected ErrPathEscape, got %v", tok, err)
		}
	}

	if _, err := Resolve(roots, EncodeID("Unknown", "")); !errors.Is(err, ErrRootNotFound) {
		t.Errorf("expected ErrRootNotFound, got %v", err)
	}
}

func TestListDirNaturalOrder(t *testing.T) {
	rootDir := t.TempDir()
	for _, d := range []string{"Arc 10", "Arc 2", ".hidden"} {
		if err := os.MkdirAll(filepath.Join(rootDir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"Vol 10.cbr", "Vol 2.cbz", "notes.txt", ".DS_Store"} {
		if err := os.WriteFile(filepath.Join(rootDir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	roots := []config.Root{{Name: "Main", Path: rootDir}}
	rp, err := Resolve(roots, EncodeID("Main", ""))
	if err != nil {
		t.Fatal(err)
	}
	folders, comics, err := ListDir(rp)
	if err != nil {
		t.Fatal(err)
	}

	if len(folders) != 2 || folders[0].Name != "Arc 2" || folders[1].Name != "Arc 10" {
		t.Fatalf("unexpected folders: %+v", folders)
	}
	if len(comics) != 2 || comics[0].Name != "Vol 2.cbz" || comics[1].Name != "Vol 10.cbr" {
		t.Fatalf("unexpected comics: %+v", comics)
	}
}
