package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCleanMedia(t *testing.T) {
	t.Chdir(t.TempDir())
	day := 24 * time.Hour
	for _, c := range []struct {
		path string
		age  time.Duration
		kept bool
	}{
		{"store/messages.db", 90 * day, true},
		{"store/1@lid/old.jpg", 2 * day, false},
		{"store/1@lid/new.jpg", time.Hour, true},
		{"store/outgoing/a/old.jpg", 31 * day, false},
		{"store/outgoing/b/new.jpg", 29 * day, true},
	} {
		if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(c.path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-c.age)
		if err := os.Chtimes(c.path, when, when); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := os.Stat(c.path); (err == nil) != c.kept {
				t.Errorf("%s: kept = %v, want %v", c.path, err == nil, c.kept)
			}
		}()
	}
	if n, _ := cleanMedia(); n != 2 {
		t.Errorf("deleted %d files, want 2", n)
	}
	if _, err := os.Stat("store/outgoing/a"); err == nil {
		t.Error("the emptied folder should be gone")
	}
}
