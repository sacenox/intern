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
	if _, _, err := sm.EnsureSpaceDir(spaceInfo, []string{"demo"}, nil); err != nil {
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

	// ChangedFilesInWorktree detects uncommitted AND committed branch changes.
	changed := ChangedFilesInWorktree(wtPath)
	if len(changed) != 1 || changed[0] != "README.md" {
		t.Fatalf("ChangedFilesInWorktree uncommitted = %v, want [README.md]", changed)
	}
	if err := os.WriteFile(filepath.Join(wtPath, "committed.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(wtPath, "add", "committed.go"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(wtPath, "commit", "-m", "add committed.go"); err != nil {
		t.Fatal(err)
	}
	changedAfterCommit := ChangedFilesInWorktree(wtPath)
	if len(changedAfterCommit) != 2 || changedAfterCommit[0] != "README.md" || changedAfterCommit[1] != "committed.go" {
		t.Fatalf("ChangedFilesInWorktree committed+uncommitted = %v, want [README.md committed.go]", changedAfterCommit)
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

	// Reject intermediate-directory symlink traversal inside worker .space-inputs/.
	outsideDir := t.TempDir()
	if err := os.RemoveAll(filepath.Join(wtPath, ".space-inputs", "specs")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(wtPath, ".space-inputs", "specs")); err != nil {
		t.Fatal(err)
	}
	if _, err := hm.CopySpaceFilesToWorker("ch-54", wtPath, []string{"specs/plan.md"}); err == nil {
		t.Fatal("expected symlink intermediate dir in .space-inputs rejected")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "plan.md")); !os.IsNotExist(err) {
		t.Fatal("file escaped through symlinked intermediate directory!")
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

	// Reject a non-git subdirectory under repos_dir even when repos_dir itself is inside a parent git repo.
	parentGitDir := t.TempDir()
	initTestGitRepo(t, parentGitDir)
	nestedReposDir := filepath.Join(parentGitDir, "repos")
	nonGitSub := filepath.Join(nestedReposDir, "plain-folder")
	if err := os.MkdirAll(nonGitSub, 0o700); err != nil {
		t.Fatal(err)
	}
	hmNested := newHabitatManager(stateDir, nestedReposDir, sm)
	if _, err := hmNested.ValidateProjectRepo("plain-folder"); err == nil {
		t.Fatal("expected non-git subdirectory inside a parent git repo to be rejected")
	}
}
