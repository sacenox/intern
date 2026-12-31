package main

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSkillFrontmatter(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		wantName string
		wantDesc string
	}{
		{
			name: "single line plain with colon and comment",
			input: "---\n" +
				"name: design\n" +
				"description: Visual & product design: calm, clear # inline comment\n" +
				"disable-model-invocation: true\n" +
				"---\n# Body\n",
			wantName: "design",
			wantDesc: "Visual & product design: calm, clear",
		},
		{
			name: "single and double quoted scalars",
			input: "---\n" +
				"name: 'my-''quoted''-skill'\n" +
				"description: \"Double quoted \\\"text\\\" with # hash and\\nline\"\n" +
				"---\n",
			wantName: "my-'quoted'-skill",
			wantDesc: "Double quoted \"text\" with # hash and\nline",
		},
		{
			name: "folded strip block scalar >-",
			input: "---\n" +
				"name: agy-customizations\n" +
				"description: >-\n" +
				"  Comprehensive guide and reference.\n" +
				"  Use to explain how customizations work,\n" +
				"  and guide creation.\n" +
				"other: value\n" +
				"---\n",
			wantName: "agy-customizations",
			wantDesc: "Comprehensive guide and reference. Use to explain how customizations work, and guide creation.",
		},
		{
			name: "folded block scalar > with paragraph break",
			input: "---\n" +
				"name: para\n" +
				"description: >\n" +
				"  First line\n" +
				"  continues here.\n" +
				"\n" +
				"  Second paragraph.\n" +
				"---\n",
			wantName: "para",
			wantDesc: "First line continues here.\nSecond paragraph.",
		},
		{
			name: "literal block scalar | and |-",
			input: "---\n" +
				"name: lit\n" +
				"description: |-\n" +
				"  Line one\n" +
				"  Line two\n" +
				"---\n",
			wantName: "lit",
			wantDesc: "Line one\nLine two",
		},
		{
			name: "literal block scalar | default clip",
			input: "---\n" +
				"name: lit-clip\n" +
				"description: |\n" +
				"  Alpha\n" +
				"  Beta\n" +
				"---\n",
			wantName: "lit-clip",
			wantDesc: "Alpha\nBeta",
		},
		{
			name: "BOM and CRLF with plain multiline continuation",
			input: "\xef\xbb\xbf---\r\n" +
				"name: crlf-skill\r\n" +
				"description: First part\r\n" +
				"  second part\r\n" +
				"---\r\nBody\r\n",
			wantName: "crlf-skill",
			wantDesc: "First part second part",
		},
		{
			name:     "no frontmatter",
			input:    "# Just Markdown\nNo frontmatter here.\n",
			wantName: "",
			wantDesc: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotName, gotDesc := parseSkillFrontmatter(tc.input)
			if gotName != tc.wantName || gotDesc != tc.wantDesc {
				t.Errorf("parseSkillFrontmatter:\ngot  name=%q desc=%q\nwant name=%q desc=%q", gotName, gotDesc, tc.wantName, tc.wantDesc)
			}
		})
	}
}

func TestSkillDiscoveryPrecedenceLiveReloadAndNoHostPathLeak(t *testing.T) {
	base := t.TempDir()
	dir1 := filepath.Join(base, "dir1")
	dir2 := filepath.Join(base, "dir2")
	singleDir := filepath.Join(base, "single-skill")
	missingDir := filepath.Join(base, "does-not-exist")

	writeSkill := func(dir, content string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// dir1 has "design" (wins over dir2/design) and "fallback-name" (no frontmatter name).
	writeSkill(filepath.Join(dir1, "design"), "---\nname: design\ndescription: Dir1 design wins\n---\n# Dir1 Design\n")
	if err := os.MkdirAll(filepath.Join(dir1, "design", "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir1, "design", "docs", "tokens.md"), []byte("tokens"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir1, "design", ".hidden"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir1, "design", ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir1, "design", ".git", "config"), []byte("gitcfg"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeSkill(filepath.Join(dir1, "fallback-name"), "# No Frontmatter Skill\n")

	// dir2 has duplicate "design" (must lose to dir1) and unique "sharpen".
	writeSkill(filepath.Join(dir2, "design"), "---\nname: design\ndescription: Dir2 design loses\n---\n# Dir2 Design\n")
	writeSkill(filepath.Join(dir2, "sharpen"), "---\nname: sharpen\ndescription: >-\n  Deepen a rough\n  prompt.\n---\n# Sharpen\n")

	// singleDir has SKILL.md directly at root.
	writeSkill(singleDir, "---\ndescription: Direct single skill\n---\n# Direct\n")

	var logBuf bytes.Buffer
	sm := newSkillManager([]string{missingDir, dir1, dir2, singleDir}, log.New(&logBuf, "", 0))

	list := sm.List()
	if !strings.Contains(logBuf.String(), "skills warning:") {
		t.Fatalf("expected warning logged for missing skill_dir, got %q", logBuf.String())
	}

	// Deterministic sorted order: design, fallback-name, sharpen, single-skill.
	wantNames := []string{"design", "fallback-name", "sharpen", "single-skill"}
	if len(list) != len(wantNames) {
		t.Fatalf("got %d skills (%+v), want %v", len(list), list, wantNames)
	}
	for i, want := range wantNames {
		if list[i].Name != want {
			t.Errorf("list[%d].Name = %q, want %q", i, list[i].Name, want)
		}
	}
	if list[0].Description != "Dir1 design wins" {
		t.Fatalf("precedence failed: design description = %q, want Dir1 design wins", list[0].Description)
	}
	if len(list[0].Files) != 1 || list[0].Files[0] != "docs/tokens.md" {
		t.Fatalf("design helper files = %v, want [docs/tokens.md] (skipping SKILL.md and dot files)", list[0].Files)
	}
	if list[2].Description != "Deepen a rough prompt." {
		t.Fatalf("sharpen description = %q", list[2].Description)
	}

	// JSON output and rendered prompt index must NEVER contain host filesystem paths.
	rawJSON, _ := json.Marshal(list)
	if strings.Contains(string(rawJSON), base) {
		t.Fatalf("skill_list JSON leaked host path %q: %s", base, rawJSON)
	}
	rendered := RenderSkillsIndex(list)
	if strings.Contains(rendered, base) {
		t.Fatalf("RenderSkillsIndex leaked host path %q: %s", base, rendered)
	}
	if !strings.Contains(rendered, "If a skill is relevant to the task, call `skill_load` with its name before proceeding.") {
		t.Fatalf("RenderSkillsIndex missing instruction: %s", rendered)
	}

	// Load SKILL.md and helper file.
	body, normFile, err := sm.Load("design", "")
	if err != nil || normFile != "SKILL.md" || !strings.Contains(body, "# Dir1 Design") {
		t.Fatalf("Load design SKILL.md: norm=%q err=%v body=%q", normFile, err, body)
	}
	helper, normFile, err := sm.Load("design", "docs/tokens.md")
	if err != nil || normFile != "docs/tokens.md" || helper != "tokens" {
		t.Fatalf("Load helper file: norm=%q err=%v body=%q", normFile, err, helper)
	}

	// Live reload: add a new skill and edit an existing one without recreating SkillManager.
	writeSkill(filepath.Join(dir2, "e-prime"), "---\nname: e-prime\ndescription: Remove to be\n---\n# E-Prime v1\n")
	writeSkill(filepath.Join(dir1, "design"), "---\nname: design\ndescription: Updated description\n---\n# Dir1 Design v2\n")

	list2 := sm.List()
	if len(list2) != 5 {
		t.Fatalf("live reload failed: got %d skills (%+v), want 5", len(list2), list2)
	}
	if list2[0].Description != "Updated description" {
		t.Fatalf("live reload edit failed: design desc = %q", list2[0].Description)
	}
	body2, _, err := sm.Load("e-prime", "")
	if err != nil || !strings.Contains(body2, "# E-Prime v1") {
		t.Fatalf("live reload Load new skill failed: err=%v body=%q", err, body2)
	}
}

func TestSkillLoadSecuritySymlinksTraversalBinaryAndSizeCap(t *testing.T) {
	base := t.TempDir()
	skillDir := filepath.Join(base, "skills", "safe")
	outsideDir := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(skillDir, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: safe\ndescription: Safe skill\n---\nHello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink file escaping skillDir.
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(skillDir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	// Symlink directory escaping skillDir.
	if err := os.Symlink(outsideDir, filepath.Join(skillDir, "linked-dir")); err != nil {
		t.Fatal(err)
	}
	// Hidden file inside skillDir.
	if err := os.WriteFile(filepath.Join(skillDir, ".env"), []byte("SECRET=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Binary file with NUL byte.
	if err := os.WriteFile(filepath.Join(skillDir, "docs", "bin.dat"), []byte("abc\x00def"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Invalid UTF-8 file.
	if err := os.WriteFile(filepath.Join(skillDir, "docs", "badutf8.txt"), []byte{0xff, 0xfe, 0xfd}, 0o600); err != nil {
		t.Fatal(err)
	}
	// Oversized file (> 256 KB).
	if err := os.WriteFile(filepath.Join(skillDir, "docs", "huge.txt"), bytes.Repeat([]byte("a"), SkillFileMaxBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}

	sm := newSkillManager([]string{filepath.Join(base, "skills")}, nil)

	// Helper file listing must skip symlinks and dot files.
	list := sm.List()
	if len(list) != 1 {
		t.Fatalf("expected 1 skill, got %+v", list)
	}
	for _, f := range list[0].Files {
		if f == "link.txt" || strings.HasPrefix(f, "linked-dir") || f == ".env" {
			t.Errorf("skill_list must not expose symlink or hidden file %q", f)
		}
	}

	// All unsafe file loads must fail AND must NOT leak host paths in error messages.
	badFiles := []string{
		"../outside/secret.txt",
		"docs/../../outside/secret.txt",
		"/etc/passwd",
		`docs\bin.dat`,
		"link.txt",
		"linked-dir/secret.txt",
		".env",
		"docs",
		"docs/bin.dat",
		"docs/badutf8.txt",
		"docs/huge.txt",
		"docs/missing.txt",
		"bad\x00name.txt",
	}
	for _, bf := range badFiles {
		if content, _, err := sm.Load("safe", bf); err == nil {
			t.Errorf("expected Load(%q) rejected, got %q", bf, content)
		} else if strings.Contains(err.Error(), base) {
			t.Errorf("Load(%q) error leaked host path %q: %v", bf, base, err)
		}
	}
}

func TestRenderSkillsIndexOmitEmptyAndBudget(t *testing.T) {
	if got := RenderSkillsIndex(nil); got != "" {
		t.Fatalf("expected empty RenderSkillsIndex for nil skills, got %q", got)
	}
	var many []SkillSummary
	longDesc := strings.Repeat("word ", 100)
	for i := 0; i < 40; i++ {
		many = append(many, SkillSummary{
			Name:        "skill-" + string(rune('a'+(i%26))) + "-" + string(rune('0'+(i%10))),
			Description: longDesc,
		})
	}
	rendered := RenderSkillsIndex(many)
	if len(rendered) > SkillsPromptMaxBytes {
		t.Fatalf("RenderSkillsIndex length %d exceeds cap %d", len(rendered), SkillsPromptMaxBytes)
	}
	if !strings.Contains(rendered, "call `skill_list`") {
		t.Fatalf("expected overflow footer in capped skills index:\n%s", rendered)
	}
}

func TestDaemonSkillsEndpointsAuthAndPromptIntegration(t *testing.T) {
	d, mux, _ := newTestDaemonHTTP(t)
	skillsBase := t.TempDir()
	skillDir := filepath.Join(skillsBase, "design")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: design\ndescription: Calm visual design\n---\n# Design Rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "palette.md"), []byte("Slate & cobalt"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.skills = newSkillManager([]string{skillsBase}, nil)

	sp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 54, Type: "text", Name: "alpha-dev"})
	if err != nil {
		t.Fatal(err)
	}

	// Coordinator AGENTS.md includes Available skills without host paths.
	agentsRaw, err := os.ReadFile(d.spaces.AgentsPath(sp.SpaceID))
	if err != nil {
		t.Fatal(err)
	}
	agentsText := string(agentsRaw)
	if !strings.Contains(agentsText, "## Available skills") || !strings.Contains(agentsText, "- design: Calm visual design") {
		t.Fatalf("AGENTS.md missing Available skills block:\n%s", agentsText)
	}
	if strings.Contains(agentsText, skillsBase) {
		t.Fatalf("AGENTS.md leaked host skill path %q", skillsBase)
	}

	// Fresh worker prompt includes Available skills without host paths.
	workerPrompt := d.runtime.buildWorkerPrompt(sp, WorkerRecord{ID: "w-1", SpaceID: sp.SpaceID}, nil, true, false)
	if !strings.Contains(workerPrompt, "## Available skills") || !strings.Contains(workerPrompt, "- design: Calm visual design") {
		t.Fatalf("worker prompt missing Available skills block:\n%s", workerPrompt)
	}
	if strings.Contains(workerPrompt, skillsBase) {
		t.Fatalf("worker prompt leaked host skill path %q", skillsBase)
	}

	// Unauthenticated requests fail closed with 403.
	for _, path := range []string{"/skills", "/skills/load?name=design"} {
		if rec := doReq(t, mux, "GET", path, nil, nil); rec.Code != http.StatusForbidden {
			t.Errorf("unauthenticated GET %s expected 403, got %d", path, rec.Code)
		}
	}

	// Coordinator token can list and load skills.
	coordTok := d.issueMCPToken(MCPRoleCoordinator, sp.SpaceID, "")
	coordHdr := map[string]string{"Authorization": "Bearer " + coordTok}
	rec := doReq(t, mux, "GET", "/skills", coordHdr, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("coordinator GET /skills failed: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), skillsBase) {
		t.Fatalf("GET /skills leaked host path: %s", rec.Body.String())
	}
	var summaries []SkillSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &summaries); err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0].Name != "design" || len(summaries[0].Files) != 1 || summaries[0].Files[0] != "palette.md" {
		t.Fatalf("unexpected /skills payload: %+v", summaries)
	}

	loadRec := doReq(t, mux, "GET", "/skills/load?name=design", coordHdr, nil)
	if loadRec.Code != http.StatusOK || !strings.Contains(loadRec.Body.String(), "# Design Rules") {
		t.Fatalf("coordinator GET /skills/load failed: %d %s", loadRec.Code, loadRec.Body.String())
	}

	// Start a worker and verify worker token can also call /skills and /skills/load.
	r1 := doReq(t, mux, "POST", "/worker/start", coordHdr, map[string]any{
		"title": "skill-check", "prompt": "check skills",
	})
	if r1.Code != http.StatusOK {
		t.Fatalf("worker start failed: %d %s", r1.Code, r1.Body.String())
	}
	var wResp struct {
		Worker WorkerRecord `json:"worker"`
	}
	_ = json.Unmarshal(r1.Body.Bytes(), &wResp)
	workerTok := d.issueMCPToken(MCPRoleWorker, sp.SpaceID, wResp.Worker.ID)
	workerHdr := map[string]string{"Authorization": "Bearer " + workerTok}

	wList := doReq(t, mux, "GET", "/skills", workerHdr, nil)
	if wList.Code != http.StatusOK || !strings.Contains(wList.Body.String(), `"design"`) {
		t.Fatalf("worker GET /skills failed: %d %s", wList.Code, wList.Body.String())
	}
	wLoad := doReq(t, mux, "GET", "/skills/load?name=design&file=palette.md", workerHdr, nil)
	if wLoad.Code != http.StatusOK {
		t.Fatalf("worker GET /skills/load helper failed: %d %s", wLoad.Code, wLoad.Body.String())
	}
	var loadedHelper struct {
		Name    string `json:"name"`
		File    string `json:"file"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(wLoad.Body.Bytes(), &loadedHelper); err != nil || loadedHelper.Content != "Slate & cobalt" || loadedHelper.File != "palette.md" {
		t.Fatalf("unexpected helper payload: %+v err=%v", loadedHelper, err)
	}
	wNotFound := doReq(t, mux, "GET", "/skills/load?name=nonexistent", workerHdr, nil)
	if wNotFound.Code != http.StatusNotFound {
		t.Fatalf("missing skill expected 404, got %d %s", wNotFound.Code, wNotFound.Body.String())
	}

	// Verify live skill addition bumps Space inputs_rev via refreshSpaceFiles.
	prevRev := sp.InputsRev
	if err := os.MkdirAll(filepath.Join(skillsBase, "sharpen"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillsBase, "sharpen", "SKILL.md"), []byte("---\nname: sharpen\ndescription: Deepen prompts\n---\nBody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.runtime.refreshSpaceFiles(&sp); err != nil {
		t.Fatal(err)
	}
	if sp.InputsRev != prevRev+1 {
		t.Fatalf("expected inputs_rev bump on new skill: got %d, want %d", sp.InputsRev, prevRev+1)
	}
}

func TestMCPSkillListAndLoadRoundTrip(t *testing.T) {
	d, mux, _ := newTestDaemonHTTP(t)
	skillsBase := t.TempDir()
	skillDir := filepath.Join(skillsBase, "design")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: design\ndescription: Calm visual design\n---\n# Design Body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "ref.md"), []byte("Reference notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.skills = newSkillManager([]string{skillsBase}, nil)

	sp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 54, Type: "text", Name: "alpha-dev"})
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "intern.sock")
	ln, err := listenUnix(sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})

	coordTok := d.issueMCPToken(MCPRoleCoordinator, sp.SpaceID, "")
	client := newDaemonClient(sock).withToken(coordTok).withScope(MCPRoleCoordinator, sp.SpaceID, "")

	listText, isErr := callMCPTool(client, MCPRoleCoordinator, "skill_list", json.RawMessage(`{}`))
	if isErr {
		t.Fatalf("skill_list MCP error: %s", listText)
	}
	var gotList []SkillSummary
	if err := json.Unmarshal([]byte(listText), &gotList); err != nil {
		t.Fatalf("skill_list returned invalid JSON array: %v (%s)", err, listText)
	}
	if len(gotList) != 1 || gotList[0].Name != "design" || len(gotList[0].Files) != 1 || gotList[0].Files[0] != "ref.md" {
		t.Fatalf("unexpected skill_list result: %+v", gotList)
	}

	loadText, isErr := callMCPTool(client, MCPRoleCoordinator, "skill_load", json.RawMessage(`{"name":"design"}`))
	if isErr || !strings.Contains(loadText, "# Design Body") {
		t.Fatalf("skill_load SKILL.md failed: isErr=%v text=%q", isErr, loadText)
	}
	helperText, isErr := callMCPTool(client, MCPRoleCoordinator, "skill_load", json.RawMessage(`{"name":"design","file":"ref.md"}`))
	if isErr || helperText != "Reference notes\n" {
		t.Fatalf("skill_load helper failed: isErr=%v text=%q", isErr, helperText)
	}
}
