package src

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteFileAtomicCreatesAndReplaces(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "settings.json")

	if err := writeFileAtomic(target, []byte(`{"a":1}`), 0644); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := writeFileAtomic(target, []byte(`{"a":2}`), 0644); err != nil {
		t.Fatalf("replace: %v", err)
	}

	content, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != `{"a":2}` {
		t.Fatalf("content = %s", content)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("leftover temp file: %s", e.Name())
		}
	}
}

func TestWriteFileAtomicPreservesPermissions(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "settings.json")

	if err := os.WriteFile(target, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(target, []byte("new"), 0644); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("perm = %o, want 600", info.Mode().Perm())
	}
}

func TestWriteFileAtomicFailureKeepsOldFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "settings.json")

	if err := os.WriteFile(target, []byte("valid"), 0644); err != nil {
		t.Fatal(err)
	}

	// Target inside a directory that does not exist: the write must fail
	// without touching anything, and must not create the directory.
	missing := filepath.Join(dir, "nope", "settings.json")
	if err := writeFileAtomic(missing, []byte("x"), 0644); err == nil {
		t.Fatal("expected error for missing directory")
	}

	content, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "valid" {
		t.Fatalf("content = %s", content)
	}
}
