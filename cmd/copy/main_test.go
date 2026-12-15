/*
Copyright 2026 Ardika Saputro.
Licensed under the Apache License, Version 2.0.
*/

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestCopyDir_RecursiveAndAtomic(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()

	files := map[string]string{
		"manifest.json":      `{"schemaVersion":"v1"}` + "\n",
		"aws/us-east-1.json": `{"defaultRegion":"us-east-1"}` + "\n",
		"aws/eu-west-1.json": `{"defaultRegion":"eu-west-1"}` + "\n",
	}
	for rel, content := range files {
		p := filepath.Join(src, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Pre-populate an existing file to confirm atomic overwrite works.
	if err := os.WriteFile(filepath.Join(dst, "manifest.json"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := copyDir(src, dst); err != nil {
		t.Fatalf("copyDir: %v", err)
	}

	for rel, want := range files {
		p := filepath.Join(dst, rel)
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		if !bytes.Equal(got, []byte(want)) {
			t.Errorf("%s content = %q, want %q", rel, got, want)
		}
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o644 {
			t.Errorf("%s mode = %o, want 0644", rel, perm)
		}
	}

	awsInfo, err := os.Stat(filepath.Join(dst, "aws"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := awsInfo.Mode().Perm(); perm != 0o755 {
		t.Errorf("aws dir mode = %o, want 0755", perm)
	}
}

func TestCopyDir_MissingSourceErrors(t *testing.T) {
	if err := copyDir(filepath.Join(t.TempDir(), "does-not-exist"), t.TempDir()); err == nil {
		t.Fatal("expected error for missing source")
	}
}
