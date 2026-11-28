package local

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSetTempDir(t *testing.T) {
	dir := t.TempDir()
	before := os.TempDir()
	restore := setTempDir(dir)
	if got := os.TempDir(); got != dir {
		t.Fatalf("os.TempDir() = %q while set, want %q", got, dir)
	}
	f, err := os.CreateTemp("", "embedded_postgres_log")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if filepath.Dir(f.Name()) != dir {
		t.Fatalf("temp file went to %s", f.Name())
	}
	restore()
	restore() // twice is harmless
	if got := os.TempDir(); got != before {
		t.Fatalf("os.TempDir() = %q after restore, want %q", got, before)
	}
	removeLibraryLogs(dir)
	if _, err := os.Stat(f.Name()); !os.IsNotExist(err) {
		t.Fatalf("library log was not removed: %v", err)
	}
}
