package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func initTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
	} {
		if _, err := runGit(dir, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(dir, "add", "README.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(dir, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
}

func TestHabitatManagerWorktreeScratchFilesAndCleanup(t *testing.T) {
	stateDir := t.TempDir()
	reposDir := t.TempDir()
	repoPath := filepath.Join(reposDir, "demo")
	initTestGitRepo(t, repoPath)

	sm := newSpaceManager(stateDir, reposDir)
	spaceInfo := SpaceInfo{SpaceID: "ch-54", ChannelID: 54, ChannelName: "dev", Scope: "shared"}
	if _, _, err := sm.EnsureSpaceDir(spaceInfo, []string{"demo"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sm.WriteSpaceFile("ch-54", "specs/plan.md", "# Plan\n"); err != nil {
		t.Fatal(err)
	}

	hm := newHabitatManager(stateDir, reposDir, sm)

	// Reject invalid project names.
	for _, bad := range []string{"../demo", "a/b", "missing", ""} {
		if _, _, err := hm.CreateRepoWorktree("w-bad", bad, "test"); err == nil {
			t.Errorf("expected error for invalid project %q", bad)
		}
	}

	// Create isolated git worktree.
	wtPath, branch, err := hm.CreateRepoWorktree("w-1234", "demo", "Fix WS Reconnect!")
	if err != nil {
		t.Fatalf("CreateRepoWorktree: %v", err)
	}
	if branch != "intern/w-1234-fix-ws-reconnect" {
		t.Fatalf("branch = %q, want intern/w-1234-fix-ws-reconnect", branch)
	}
	if !strings.HasPrefix(wtPath, filepath.Join(stateDir, "worktrees")) {
		t.Fatalf("worktree path %q not under state_dir/worktrees", wtPath)
	}

	// Editing in worktree must NOT modify primary checkout.
	if err := os.WriteFile(filepath.Join(wtPath, "README.md"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	primaryRaw, err := os.ReadFile(filepath.Join(repoPath, "README.md"))
	if err != nil || string(primaryRaw) != "hello\n" {
		t.Fatalf("primary checkout modified: %q (%v)", string(primaryRaw), err)
	}

	// ChangedFilesInWorktree detects README.md.
	changed := ChangedFilesInWorktree(wtPath)
	if len(changed) != 1 || changed[0] != "README.md" {
		t.Fatalf("ChangedFilesInWorktree = %v, want [README.md]", changed)
	}

	// Copy explicit files from Space files/ into .space-inputs/.
	copied, err := hm.CopySpaceFilesToWorker("ch-54", wtPath, []string{"specs/plan.md"})
	if err != nil || len(copied) != 1 || copied[0] != ".space-inputs/specs/plan.md" {
		t.Fatalf("CopySpaceFilesToWorker: copied=%v err=%v", copied, err)
	}
	got, err := os.ReadFile(filepath.Join(wtPath, ".space-inputs", "specs", "plan.md"))
	if err != nil || string(got) != "# Plan\n" {
		t.Fatalf("copied file mismatch: %q (%v)", string(got), err)
	}

	// Cleanup removes worktree cleanly.
	if err := hm.CleanupHabitat("demo", wtPath); err != nil {
		t.Fatalf("CleanupHabitat worktree: %v", err)
	}
	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists after cleanup")
	}

	// Scratch worker habitat & cleanup.
	scPath, err := hm.CreateScratchDir("w-9999")
	if err != nil {
		t.Fatalf("CreateScratchDir: %v", err)
	}
	if err := hm.CleanupHabitat("", scPath); err != nil {
		t.Fatalf("CleanupHabitat scratch: %v", err)
	}
	if _, err := os.Stat(scPath); !os.IsNotExist(err) {
		t.Fatalf("scratch dir still exists after cleanup")
	}

	// Refuse cleanup outside state_dir.
	if err := hm.CleanupHabitat("demo", repoPath); err == nil {
		t.Fatal("expected cleanup of repo outside state_dir refused")
	}
}
