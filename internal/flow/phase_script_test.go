package flow

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPhaseScriptReadsOnlyVerifiedBytes(t *testing.T) {
	dir := t.TempDir()
	payload := []byte("#!/bin/sh\nexit 42\n")
	if err := os.WriteFile(filepath.Join(dir, "script"), payload, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, root, path, digest string
	}{
		{"traversal", dir, "../script", ""},
		{"missing root", filepath.Join(dir, "missing"), "script", ""},
		{"missing script", dir, "missing", ""},
		{"stale digest", dir, "script", hash([]byte("an older generation"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ReadScript(tc.root, tc.path, tc.digest); err == nil {
				t.Fatal("accepted invalid script reference")
			}
		})
	}
	if got, err := ReadScript(dir, "./script", hash(payload)); err != nil || string(got) != string(payload) {
		t.Fatalf("verified bytes: %q, %v", got, err)
	}
}
