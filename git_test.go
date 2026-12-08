package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCoAuthorFor(t *testing.T) {
	cfg := Config{
		Users: map[string]UserIdentity{
			"Alice": {Name: "Alice Example", Email: "alice@example.com"},
			"empty": {Name: "No Email"},
		},
	}
	if got := cfg.coAuthorFor("alice"); got != "Alice Example <alice@example.com>" {
		t.Fatalf("coAuthorFor(alice) = %q", got)
	}
	if got := cfg.coAuthorFor("empty"); got != "" {
		t.Fatalf("coAuthorFor(empty) = %q, want empty", got)
	}
	if got := cfg.coAuthorFor("bob"); got != "" {
		t.Fatalf("coAuthorFor(bob) = %q, want empty", got)
	}
}

func TestPRFooterFormatting(t *testing.T) {
	chCtx := ActiveContext{
		HasEvent:    true,
		ChannelType: "text",
		ChannelName: "dev",
		MessageID:   42,
		Author:      "alice",
	}
	got := appendPRFooter("Summary of change", chCtx)
	want := "Summary of change\n\n---\nRequested by @alice in #dev (msg #42) via intern"
	if got != want {
		t.Fatalf("channel footer:\n got: %q\nwant: %q", got, want)
	}
	if again := appendPRFooter(got, chCtx); again != want {
		t.Fatalf("appendPRFooter should be idempotent, got %q", again)
	}

	threadCtx := chCtx
	threadCtx.ThreadRootID = 10
	gotThread := appendPRFooter("", threadCtx)
	wantThread := "---\nRequested by @alice in #dev (thread #10, msg #42) via intern"
	if gotThread != wantThread {
		t.Fatalf("thread footer:\n got: %q\nwant: %q", gotThread, wantThread)
	}

	dmCtx := ActiveContext{
		HasEvent:    true,
		ChannelType: "dm",
		ChannelName: "alice",
		MessageID:   77,
		Author:      "alice",
	}
	gotDM := appendPRFooter("Fix bug", dmCtx)
	wantDM := "Fix bug\n\n---\nRequested by @alice in DM (msg #77) via intern"
	if gotDM != wantDM {
		t.Fatalf("dm footer:\n got: %q\nwant: %q", gotDM, wantDM)
	}

	none := appendPRFooter("Standalone", ActiveContext{})
	wantNone := "Standalone\n\n---\nOpened via intern"
	if none != wantNone {
		t.Fatalf("no-event footer:\n got: %q\nwant: %q", none, wantNone)
	}
}

func TestBlockedGitToolReason(t *testing.T) {
	blocked := []string{
		"git commit -m fix",
		"git -C /tmp/repo commit -m fix",
		"/usr/bin/git commit --amend",
		"git add -A && git commit -m fix",
		"GIT_AUTHOR_NAME=bot git commit -m fix",
		"gh pr create --title x",
		"gh -R owner/repo pr create --base main",
		"git push origin feat && gh pr create --fill",
	}
	for _, cmd := range blocked {
		if reason := blockedGitToolReason(cmd); reason == "" {
			t.Errorf("expected %q to be blocked", cmd)
		}
	}

	allowed := []string{
		"intern commit -m fix",
		"/usr/local/bin/intern commit --repo /tmp/repo -m fix",
		"intern pr --title x --body y",
		"git status",
		"git log -1",
		"gh pr view 12",
		"echo \"git commit -m not a real command\"",
		"intern reply 55 \"use git commit carefully\"",
	}
	for _, cmd := range allowed {
		if reason := blockedGitToolReason(cmd); reason != "" {
			t.Errorf("expected %q to be allowed, got reason %q", cmd, reason)
		}
	}
}

func TestPreToolHookEnforceGitTools(t *testing.T) {
	t.Setenv("INTERN_ACP", "")
	opts := preToolHookOpts{
		Allow:           []string{"*"},
		EnforceGitTools: true,
	}

	var out bytes.Buffer
	sandboxedCommit := `{"toolCall":{"name":"run_command","args":{"CommandLine":"git commit -m test","BypassSandbox":false}}}`
	if err := runPreToolHook(nil, opts, strings.NewReader(sandboxedCommit), &out); err != nil {
		t.Fatalf("sandboxed commit hook: %v", err)
	}
	var got preToolHookOutput
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Decision != "deny" || !strings.Contains(got.Reason, "intern commit") {
		t.Fatalf("expected deny for raw git commit: %+v (%v)", got, err)
	}

	out.Reset()
	prCreate := `{"toolCall":{"name":"run_command","args":{"CommandLine":"gh pr create --title test","BypassSandbox":true}}}`
	if err := runPreToolHook(nil, opts, strings.NewReader(prCreate), &out); err != nil {
		t.Fatalf("pr create hook: %v", err)
	}
	got = preToolHookOutput{}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Decision != "deny" || !strings.Contains(got.Reason, "intern pr") {
		t.Fatalf("expected deny for raw gh pr create: %+v (%v)", got, err)
	}

	out.Reset()
	internCommit := `{"toolCall":{"name":"run_command","args":{"CommandLine":"intern commit -m test","BypassSandbox":true}}}`
	if err := runPreToolHook(nil, opts, strings.NewReader(internCommit), &out); err != nil {
		t.Fatalf("intern commit hook: %v", err)
	}
	got = preToolHookOutput{}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Decision != "allow" {
		t.Fatalf("expected allow for intern commit: %+v (%v)", got, err)
	}
}

func TestRunCommitCommandAddsTrailer(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return string(out)
	}
	run("init")
	run("config", "user.name", "Intern Bot")
	run("config", "user.email", "intern@example.com")
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "hello.txt")

	if err := runCommitCommand(nil, Config{}, []string{
		"--repo", dir,
		"--co-author", "Alice Example <alice@example.com>",
		"-m", "Add greeting",
	}); err != nil {
		t.Fatalf("runCommitCommand: %v", err)
	}

	msg := run("log", "-1", "--format=%B")
	if !strings.Contains(msg, "Add greeting") || !strings.Contains(msg, "Co-Authored-By: Alice Example <alice@example.com>") {
		t.Fatalf("unexpected commit message:\n%s", msg)
	}
}
