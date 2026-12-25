package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Downloaded media lives in store/<chat JID>/ on the persistent volume. It's
// a cache: a file can be downloaded again from WhatsApp while its servers
// still hold it, so files unused for mediaTTL are deleted.
const mediaTTL = 24 * time.Hour

// Files the MCP server downloaded from links in order to send them are in
// store/outgoing/<random>/ (see fetch.py), and are deleted after outgoingTTL.
const outgoingTTL = 30 * 24 * time.Hour

// cleanMedia deletes expired media files, and their folders once empty. Only
// folders named like a chat JID and those in outgoing are touched, never the
// databases.
func cleanMedia() (files int, bytes int64) {
	files, bytes = cleanFolders("store/*@*", mediaTTL)
	n, b := cleanFolders("store/outgoing/*", outgoingTTL)
	return files + n, bytes + b
}

// cleanFolders deletes files older than ttl directly inside the folders that
// match pattern, and the folders this leaves empty.
func cleanFolders(pattern string, ttl time.Duration) (files int, bytes int64) {
	dirs, _ := filepath.Glob(pattern)
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		left := len(entries)
		for _, e := range entries {
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) < ttl {
				continue
			}
			if os.Remove(filepath.Join(dir, e.Name())) == nil {
				files++
				bytes += info.Size()
				left--
			}
		}
		if left == 0 && len(entries) > 0 {
			os.Remove(dir)
		}
	}
	return files, bytes
}

func runMediaCleaner() {
	for {
		if n, b := cleanMedia(); n > 0 {
			fmt.Printf("Media cleanup: deleted %d expired files (%d KB)\n", n, b/1024)
		}
		time.Sleep(time.Hour)
	}
}
