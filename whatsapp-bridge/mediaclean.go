package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Downloaded media lives in store/<chat JID>/ on the persistent volume. It's
// a cache: a file can be downloaded again from WhatsApp while its servers
// still hold it, so files unused for mediaTTL are deleted.
const mediaTTL = 24 * time.Hour

// cleanMedia deletes media files not used for mediaTTL, and chat folders left
// empty. Only folders named like a chat JID are touched, never the databases.
func cleanMedia() (files int, bytes int64) {
	dirs, _ := filepath.Glob("store/*@*")
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		left := len(entries)
		for _, e := range entries {
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) < mediaTTL {
				continue
			}
			if os.Remove(filepath.Join(dir, e.Name())) == nil {
				files++
				bytes += info.Size()
				left--
			}
		}
		if left == 0 && strings.Contains(filepath.Base(dir), "@") {
			os.Remove(dir)
		}
	}
	return files, bytes
}

func runMediaCleaner() {
	for {
		if n, b := cleanMedia(); n > 0 {
			fmt.Printf("Media cleanup: deleted %d files (%d KB) unused for %s\n", n, b/1024, mediaTTL)
		}
		time.Sleep(time.Hour)
	}
}
