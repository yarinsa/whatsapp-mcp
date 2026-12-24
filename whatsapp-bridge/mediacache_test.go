package main

import "testing"

func TestMediaCacheName(t *testing.T) {
	for _, c := range []struct{ id, file, want string }{
		{"3EB0AB", "חשבונית.PDF", "3EB0AB.PDF"},
		{"3EB0AB", "../../messages.db", "3EB0AB.db"},
		{"../x", "a./../../b", "_x"},
		{"3EB0AB", "noext", "3EB0AB"},
	} {
		if got := mediaCacheName(c.id, c.file); got != c.want {
			t.Errorf("mediaCacheName(%q, %q) = %q, want %q", c.id, c.file, got, c.want)
		}
	}
}
