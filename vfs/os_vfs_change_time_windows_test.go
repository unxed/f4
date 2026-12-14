//go:build windows

package vfs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadChangeTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "changed.txt")
	if err := os.WriteFile(path, []byte("initial"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok := ReadChangeTime(path)
	if !ok || got.IsZero() {
		t.Fatalf("ReadChangeTime(%q) = %v, %t; want a timestamp", path, got, ok)
	}
	if err := os.WriteFile(path, []byte("updated metadata"), 0o600); err != nil {
		t.Fatal(err)
	}
	next, ok := ReadChangeTime(path)
	if !ok || next.Before(got) {
		t.Fatalf("ReadChangeTime after write = %v, %t; want timestamp >= %v", next, ok, got)
	}
}
