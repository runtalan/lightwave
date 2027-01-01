package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A reader never sees a half-written file, and nothing is left beside it.
func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	long, _ := json.Marshal(strings.Repeat("x", 1<<16))
	short, _ := json.Marshal("y")
	if err := writeFileAtomic(path, long); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			_ = writeFileAtomic(path, short)
			_ = writeFileAtomic(path, long)
		}
	}()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		b, err := os.ReadFile(path)
		if err != nil || !json.Valid(b) {
			t.Fatalf("read %d bytes, err=%v, not whole", len(b), err)
		}
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Fatalf("%d files left, want 1", len(left))
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", fi.Mode().Perm())
	}
}
