package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteReadRemoveTokenFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "intern", "token")

	if tok, err := readTokenFile(path); err != nil || tok != "" {
		t.Fatalf("expected empty token for missing file, got tok=%q err=%v", tok, err)
	}
	if err := writeTokenFile(path, "irvc_secret_123"); err != nil {
		t.Fatalf("writeTokenFile: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("got mode %04o, want 0600", got)
	}
	tok, err := readTokenFile(path)
	if err != nil || tok != "irvc_secret_123" {
		t.Fatalf("readTokenFile: tok=%q err=%v", tok, err)
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if _, err := readTokenFile(path); err == nil || !strings.Contains(err.Error(), "insecure permissions") {
		t.Fatalf("expected insecure permissions error, got %v", err)
	}

	removed, err := removeTokenFile(path)
	if err != nil || !removed {
		t.Fatalf("removeTokenFile: removed=%v err=%v", removed, err)
	}
	removed, err = removeTokenFile(path)
	if err != nil || removed {
		t.Fatalf("second removeTokenFile: removed=%v err=%v", removed, err)
	}
}

func TestResolveTokenEnvOverridesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	if err := writeTokenFile(path, "file_token"); err != nil {
		t.Fatalf("writeTokenFile: %v", err)
	}
	cfg := Config{TokenFile: path}
	if tok, err := cfg.resolveToken(); err != nil || tok != "file_token" {
		t.Fatalf("resolveToken from file: tok=%q err=%v", tok, err)
	}
	cfg.Token = "env_token"
	if tok, err := cfg.resolveToken(); err != nil || tok != "env_token" {
		t.Fatalf("resolveToken env precedence: tok=%q err=%v", tok, err)
	}
}
