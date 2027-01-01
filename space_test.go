package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSpaceFolderSetupPermissionsAndAgentsRev(t *testing.T) {
	stateDir := t.TempDir()
	reposDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(reposDir, "irvc", ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(reposDir, "not-a-repo"), 0o700); err != nil {
		t.Fatal(err)
	}

	repos := DiscoverRepos(reposDir)
	if len(repos) != 1 || repos[0] != "irvc" {
		t.Fatalf("DiscoverRepos = %v, want [irvc]", repos)
	}

	sm := newSpaceManager(stateDir, reposDir)
	info := SpaceInfo{
		SpaceID:     SpaceIDForChannel(54, false),
		ChannelID:   54,
		ChannelName: "alpha-dev",
		IsDM:        false,
		Scope:       "shared",
	}
	changed, h1, err := sm.EnsureSpaceDir(info, repos, nil)
	if err != nil || !changed || h1 == "" {
		t.Fatalf("first EnsureSpaceDir: changed=%v hash=%q err=%v", changed, h1, err)
	}

	// AGENTS.md must be 0444 read-only and front-load the core contract within 512 bytes.
	st, err := os.Stat(sm.AgentsPath(info.SpaceID))
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o444 {
		t.Fatalf("AGENTS.md perm = %o, want 0444", perm)
	}
	if len(CoordinatorContractHeader) > 512 {
		t.Fatalf("CoordinatorContractHeader is %d bytes, must fit within 512 bytes", len(CoordinatorContractHeader))
	}
	agentsRaw, err := os.ReadFile(sm.AgentsPath(info.SpaceID))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(agentsRaw), CoordinatorContractHeader) {
		t.Fatalf("AGENTS.md does not start with CoordinatorContractHeader")
	}
	if strings.Contains(string(agentsRaw), "Available skills") {
		t.Fatalf("AGENTS.md must omit Available skills when no skills are configured")
	}

	// MEMORY.md must be 0600 and files/ must be 0700.
	memSt, err := os.Stat(sm.MemoryPath(info.SpaceID))
	if err != nil || memSt.Mode().Perm() != 0o600 {
		t.Fatalf("MEMORY.md stat=%v perm=%o", err, memSt.Mode().Perm())
	}
	filesSt, err := os.Stat(sm.FilesDir(info.SpaceID))
	if err != nil || filesSt.Mode().Perm() != 0o700 {
		t.Fatalf("files/ stat=%v perm=%o", err, filesSt.Mode().Perm())
	}

	// Idempotent second call: changed=false.
	changed, h2, err := sm.EnsureSpaceDir(info, repos, nil)
	if err != nil || changed || h2 != h1 {
		t.Fatalf("second EnsureSpaceDir: changed=%v h1=%s h2=%s err=%v", changed, h1, h2, err)
	}

	// Adding a repo updates AGENTS.md cleanly even though it was 0444.
	changed, h3, err := sm.EnsureSpaceDir(info, []string{"intern", "irvc"}, nil)
	if err != nil || !changed || h3 == h1 {
		t.Fatalf("updated EnsureSpaceDir: changed=%v err=%v", changed, err)
	}

	// Adding skills updates AGENTS.md and changes hash cleanly.
	changed, h4, err := sm.EnsureSpaceDir(info, []string{"intern", "irvc"}, []SkillSummary{
		{Name: "design", Description: "Visual design preferences"},
	})
	if err != nil || !changed || h4 == h3 {
		t.Fatalf("skills EnsureSpaceDir: changed=%v h3=%s h4=%s err=%v", changed, h3, h4, err)
	}
	agentsWithSkills, err := os.ReadFile(sm.AgentsPath(info.SpaceID))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(agentsWithSkills), "## Available skills") || !strings.Contains(string(agentsWithSkills), "- design: Visual design preferences") {
		t.Fatalf("AGENTS.md missing rendered skills:\n%s", string(agentsWithSkills))
	}
}

func TestSpaceMemoryBudgetsAndSymlinkSafety(t *testing.T) {
	sm := newSpaceManager(t.TempDir(), t.TempDir())
	info := SpaceInfo{SpaceID: "dm-55", ChannelID: 55, ChannelName: "alice", IsDM: true, Scope: "private"}
	if _, _, err := sm.EnsureSpaceDir(info, nil, nil); err != nil {
		t.Fatal(err)
	}

	// Soft warning at 24 KB.
	big := strings.Repeat("a", MemorySoftWarnBytes)
	n, warn, err := sm.WriteMemory(info.SpaceID, big, "replace")
	if err != nil || n != MemorySoftWarnBytes || warn == "" {
		t.Fatalf("WriteMemory 24KB: n=%d warn=%q err=%v", n, warn, err)
	}
	_, _, _, readWarn, err := sm.ReadMemory(info.SpaceID, 0, 100)
	if err != nil || readWarn == "" {
		t.Fatalf("ReadMemory 24KB expected warning: warn=%q err=%v", readWarn, err)
	}

	// Hard cap at 256 KB.
	tooBig := strings.Repeat("b", MemoryHardCapBytes+1)
	if _, _, err := sm.WriteMemory(info.SpaceID, tooBig, "replace"); err == nil {
		t.Fatal("expected error exceeding 256 KB hard cap")
	}

	// Safe write + read in files/.
	rel, sz, err := sm.WriteSpaceFile(info.SpaceID, "reports/summary.md", "hello world")
	if err != nil || rel != "reports/summary.md" || sz != 11 {
		t.Fatalf("WriteSpaceFile: rel=%q sz=%d err=%v", rel, sz, err)
	}
	body, total, trunc, err := sm.ReadSpaceFile(info.SpaceID, "reports/summary.md", 0, 5)
	if err != nil || body != "hello" || total != 11 || !trunc {
		t.Fatalf("ReadSpaceFile paginated: body=%q total=%d trunc=%v err=%v", body, total, trunc, err)
	}

	// Reject path traversal and absolute paths.
	for _, bad := range []string{"../MEMORY.md", "/etc/passwd", "", ".", ".."} {
		if _, _, _, err := sm.ReadSpaceFile(info.SpaceID, bad, 0, 100); err == nil {
			t.Errorf("expected path %q rejected", bad)
		}
		if _, _, err := sm.WriteSpaceFile(info.SpaceID, bad, "x"); err == nil {
			t.Errorf("expected write path %q rejected", bad)
		}
	}

	// Reject symlink escape inside files/.
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(sm.FilesDir(info.SpaceID), "escape.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := sm.ReadSpaceFile(info.SpaceID, "escape.txt", 0, 100); err == nil {
		t.Fatal("expected symlink file read rejected")
	}
	if _, _, err := sm.WriteSpaceFile(info.SpaceID, "escape.txt", "overwrite"); err == nil {
		t.Fatal("expected symlink file write rejected")
	}

	// Symlink directory traversal rejected.
	dirOutside := t.TempDir()
	dirLink := filepath.Join(sm.FilesDir(info.SpaceID), "linkeddir")
	if err := os.Symlink(dirOutside, dirLink); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sm.WriteSpaceFile(info.SpaceID, "linkeddir/pwn.txt", "x"); err == nil {
		t.Fatal("expected symlink dir write rejected")
	}
}

func TestRenderSpaceBriefFixedBudget(t *testing.T) {
	info := SpaceInfo{SpaceID: "ch-54", ChannelID: 54, ChannelName: "very-long-channel-name-dev", Scope: "shared"}
	var files []SpaceFileEntry
	for i := 0; i < 100; i++ {
		files = append(files, SpaceFileEntry{Path: "reports/deeply-nested-report-file-name-number-" + string(rune('a'+(i%26))) + ".md", Size: 100})
	}
	brief := RenderSpaceBrief(info, files)
	if len(brief) > SpaceBriefMaxBytes {
		t.Fatalf("SpaceBrief is %d bytes, exceeds %d byte cap", len(brief), SpaceBriefMaxBytes)
	}
	if !strings.Contains(brief, "NOT directly from the human") {
		t.Fatalf("SpaceBrief missing sender attribution warning: %s", brief)
	}
}

func TestSpaceUTF8SafePaginationAndConcurrentAppend(t *testing.T) {
	sm := newSpaceManager(t.TempDir(), t.TempDir())
	info := SpaceInfo{SpaceID: "ch-99", ChannelID: 99, ChannelName: "dev", Scope: "shared"}
	if _, _, err := sm.EnsureSpaceDir(info, nil, nil); err != nil {
		t.Fatal(err)
	}
	// Multi-byte UTF-8 runes (emoji = 4 bytes each) must never be split mid-rune.
	text := "🚀🎉🔥"
	if _, _, err := sm.WriteSpaceFile(info.SpaceID, "utf8.txt", text); err != nil {
		t.Fatal(err)
	}
	chunk, total, trunc, err := sm.ReadSpaceFile(info.SpaceID, "utf8.txt", 0, 5)
	if err != nil || total != len(text) || !trunc || chunk != "🚀" {
		t.Fatalf("UTF-8 safe ReadSpaceFile: chunk=%q total=%d trunc=%v err=%v", chunk, total, trunc, err)
	}
	// Concurrent appends must not lose updates.
	if _, _, err := sm.WriteMemory(info.SpaceID, "", "replace"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{}, 10)
	for i := 0; i < 10; i++ {
		go func() {
			_, _, _ = sm.WriteMemory(info.SpaceID, "line\n", "append")
			done <- struct{}{}
		}()
	}
	for i := 0; i < 10; i++ {
		<-done
	}
	mem, _, _, _, err := sm.ReadMemory(info.SpaceID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(mem, "line") != 10 {
		t.Fatalf("lost concurrent memory appends: got %d lines in %q", strings.Count(mem, "line"), mem)
	}
}

func TestSpaceAgentsMDWorkersDisabledAndPersona(t *testing.T) {
	info := SpaceInfo{
		SpaceID:     "ch-77",
		ChannelID:   77,
		ChannelName: "shitposting",
		IsDM:        false,
		Scope:       "shared",
	}

	// Default (workers enabled, no persona) stays byte-for-byte identical to RenderSpaceAgentsMD.
	defRendered := RenderSpaceAgentsMD(info, []string{"demo"}, nil)
	optDefault := RenderSpaceAgentsMDWithOptions(info, []string{"demo"}, nil, SpaceRenderOptions{WorkersEnabled: true})
	if defRendered != optDefault {
		t.Fatalf("default RenderSpaceAgentsMDWithOptions diverged from RenderSpaceAgentsMD")
	}
	if !strings.Contains(defRendered, "## Available Repositories") || !strings.Contains(defRendered, "worker_start") {
		t.Fatalf("default AGENTS.md missing repo/worker sections:\n%s", defRendered)
	}

	// Workers disabled without persona: omits worker delegation & Available Repositories.
	noWorkers := RenderSpaceAgentsMDWithOptions(info, []string{"demo"}, nil, SpaceRenderOptions{WorkersEnabled: false})
	for _, forbidden := range []string{"worker_start", "worker_send", "worker_read", "worker_answer", "worker_stop", "worker_archive", "## Available Repositories"} {
		if strings.Contains(noWorkers, forbidden) {
			t.Errorf("no-workers AGENTS.md must omit %q:\n%s", forbidden, noWorkers)
		}
	}
	if strings.Contains(noWorkers, "## Persona") {
		t.Fatalf("no-persona AGENTS.md must omit ## Persona:\n%s", noWorkers)
	}

	// Workers disabled WITH persona: includes ## Persona, minimal operational contract, omits corporate tone & workers.
	withPersona := RenderSpaceAgentsMDWithOptions(info, []string{"demo"}, nil, SpaceRenderOptions{
		WorkersEnabled: false,
		PersonaText:    "You are Red. Be unhinged yet witty.",
	})
	if !strings.Contains(withPersona, "## Persona\nYou are Red. Be unhinged yet witty.") {
		t.Fatalf("AGENTS.md missing Persona section:\n%s", withPersona)
	}
	for _, forbidden := range []string{"worker_start", "## Available Repositories", "Space Coordinator", "short, plain, and specific"} {
		if strings.Contains(withPersona, forbidden) {
			t.Errorf("persona+no-workers AGENTS.md must omit %q:\n%s", forbidden, withPersona)
		}
	}
	for _, required := range []string{"intern_reply", "space_memory_write", "Shared-channel privacy"} {
		if !strings.Contains(withPersona, required) {
			t.Errorf("persona+no-workers AGENTS.md missing %q:\n%s", required, withPersona)
		}
	}

	// Oversized persona is truncated cleanly in AGENTS.md.
	hugePersona := strings.Repeat("x", AgentsPersonaMaxBytes+500)
	truncAgents := RenderSpaceAgentsMDWithOptions(info, nil, nil, SpaceRenderOptions{
		WorkersEnabled: false,
		PersonaText:    hugePersona,
	})
	if !strings.Contains(truncAgents, "truncated; full persona provided in system instructions") {
		t.Fatalf("expected oversized persona truncation note in AGENTS.md")
	}
}
