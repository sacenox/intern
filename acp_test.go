package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsRoleMCPToolRejectsLookalikes(t *testing.T) {
	cases := []struct {
		call acpToolCall
		want bool
	}{
		{acpToolCall{Name: "intern_reply"}, true},
		{acpToolCall{Name: "intern_intern_reply"}, true},
		{acpToolCall{Name: "mcp__intern__intern_reply"}, true},
		{acpToolCall{Name: "mcp_intern_intern_status"}, true},
		{acpToolCall{Name: "mcp_intern_reply"}, true},
		{acpToolCall{Title: "intern/intern_reply"}, true},
		{acpToolCall{
			Name: "call_mcp_tool",
			Args: map[string]any{"ServerName": "intern", "ToolName": "intern_reply"},
		}, true},
		{acpToolCall{
			Name:     "call_mcp_tool",
			RawInput: json.RawMessage(`{"ServerName":"intern_707b6ad4","ToolName":"intern_status"}`),
		}, true},
		{acpToolCall{
			Name: "call_mcp_tool",
			Args: map[string]any{"ServerName": "intern", "ToolName": "other_tool"},
		}, false},
		{acpToolCall{
			Name: "call_mcp_tool",
			Args: map[string]any{"ServerName": "other", "ToolName": "intern_reply"},
		}, false},
		{acpToolCall{
			Name: "call_mcp_tool",
			Args: map[string]any{"ServerName": "intern_evil", "ToolName": "intern_reply"},
		}, false},
		{acpToolCall{
			Name: "run_command",
			Args: map[string]any{"ServerName": "intern", "ToolName": "intern_reply"},
		}, false},
		{acpToolCall{Name: "shell", Title: "intern_reply"}, false},
		{acpToolCall{Title: "Run mcp_intern_intern_status"}, false},
		{acpToolCall{Title: "intern_x; echo hi", Kind: "execute"}, false},
		{acpToolCall{Title: "intern_reply", Kind: "execute"}, false},
		{acpToolCall{Name: "intern_reply", Kind: "execute"}, false},
		{acpToolCall{Title: "intern_reply; echo hi"}, false},
		{acpToolCall{Name: "execute", Title: "execute"}, false},
		{acpToolCall{}, false},
	}
	for _, tc := range cases {
		if got := isRoleMCPTool(tc.call, MCPRoleCoordinator); got != tc.want {
			t.Errorf("isRoleMCPTool(%+v) = %v, want %v", tc.call, got, tc.want)
		}
	}
}

func TestSessionSettingCall(t *testing.T) {
	parse := func(raw string) acpSessionState {
		var state acpSessionState
		if err := json.Unmarshal([]byte(raw), &state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	options := parse(`{"sessionId":"s","configOptions":[
		{"id":"model","category":"model","currentValue":"a/b"},
		{"id":"effort","category":"thought_level","currentValue":"default"},
		{"id":"agent","category":"mode","currentValue":"build"}]}`)
	modes := parse(`{"sessionId":"s","modes":{"currentModeId":"ask"}}`)

	method, params, err := sessionSettingCall(options, "mode", "plan")
	if err != nil || method != "session/set_config_option" || params["configId"] != "agent" || params["value"] != "plan" {
		t.Fatalf("config option mode: %s %v %v", method, params, err)
	}
	if method, _, err := sessionSettingCall(options, "model", "a/b"); err != nil || method != "" {
		t.Fatalf("current value needs no call: %s %v", method, err)
	}
	method, params, err = sessionSettingCall(options, "thought_level", "high")
	if err != nil || method != "session/set_config_option" || params["configId"] != "effort" || params["value"] != "high" {
		t.Fatalf("config option thought_level: %s %v %v", method, params, err)
	}
	options.applyConfigUpdate(json.RawMessage(`{"configOptions":[
		{"id":"model","category":"model","currentValue":"c/d"},
		{"id":"effort","category":"thought_level","currentValue":"high"}]}`))
	if method, _, err := sessionSettingCall(options, "thought_level", "high"); err != nil || method != "" {
		t.Fatalf("updated current value needs no call: %s %v", method, err)
	}
	options.applyConfigUpdate(json.RawMessage(`{"configOptions":[
		{"id":"model","category":"model","currentValue":"c/e"}]}`))
	if _, _, err := sessionSettingCall(options, "thought_level", "high"); err == nil {
		t.Fatal("expected an error when updated configOptions drop thought_level")
	}
	method, params, err = sessionSettingCall(modes, "mode", "code")
	if err != nil || method != "session/set_mode" || params["modeId"] != "code" {
		t.Fatalf("session mode: %s %v %v", method, params, err)
	}
	if _, _, err := sessionSettingCall(modes, "model", "a/b"); err == nil {
		t.Fatal("expected an error when the agent offers no model setting")
	}
	if method, _, err := sessionSettingCall(acpSessionState{SessionID: "s"}, "mode", "none"); err != nil || method != "" {
		t.Fatalf("mode=none should skip setting mode: %s %v", method, err)
	}
	if method, _, err := sessionSettingCall(options, "mode", "NONE"); err != nil || method != "" {
		t.Fatalf("mode=NONE should skip setting mode: %s %v", method, err)
	}
}

func TestConfigDefaultsToAGY(t *testing.T) {
	t.Setenv("INTERN_ACP_COMMAND", "")
	t.Setenv("INTERN_ACP_MODE", "")
	t.Setenv("INTERN_ACP_MODEL", "")
	t.Setenv("INTERN_ACP_THOUGHT_LEVEL", "")
	t.Setenv("INTERN_MAX_CONCURRENT_WORKERS", "")

	cfg, err := loadConfig(t.TempDir()+"/missing.json", Config{})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ACPCommand) != 2 || cfg.ACPCommand[0] != "agy" || cfg.ACPCommand[1] != "acp" {
		t.Fatalf("default ACPCommand = %v, want [agy acp]", cfg.ACPCommand)
	}
	if cfg.ACPMode != "auto" {
		t.Fatalf("default ACPMode = %q, want %q", cfg.ACPMode, "auto")
	}
	if cfg.MaxConcurrentWorkers != 6 {
		t.Fatalf("default MaxConcurrentWorkers = %d, want 6", cfg.MaxConcurrentWorkers)
	}

	override, err := loadConfig(t.TempDir()+"/missing.json", Config{
		ACPCommand: []string{"opencode", "acp"},
		ACPMode:    "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(override.ACPCommand) != 2 || override.ACPCommand[0] != "opencode" {
		t.Fatalf("override ACPCommand = %v", override.ACPCommand)
	}
	if override.ACPMode != "none" {
		t.Fatalf("override ACPMode = %q, want %q", override.ACPMode, "none")
	}
}

func TestAntigravityDetectionAndSessionMeta(t *testing.T) {
	var agyCaps acpCapabilities
	if err := json.Unmarshal([]byte(`{"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}`), &agyCaps); err != nil {
		t.Fatal(err)
	}
	agyConn := &acpConn{
		command:   []string{"/usr/local/bin/agy", "acp"},
		agentInfo: acpAgentInfo{Name: "Antigravity ACP Server", Version: "1.6.6"},
		caps:      agyCaps,
	}
	if !agyConn.isAntigravity() || !agyConn.usesAntigravitySystemPrompt() {
		t.Fatal("expected AGY detection and systemPrompt.append support")
	}
	coordProc := newACPAgentProc(MCPRoleCoordinator, "space:ch-1", "ch-1", "", "/tmp", "/tmp", "", "intern", "tok-coord", Config{}, nil)
	workerProc := newACPAgentProc(MCPRoleWorker, "worker:w-1", "ch-1", "w-1", "/tmp", "/tmp", "", "intern", "tok-worker", Config{}, nil)

	for _, method := range []string{"session/new", "session/resume"} {
		meta := coordProc.sessionMeta(agyConn, method)
		ag, _ := meta["antigravity"].(map[string]any)
		eager, _ := ag["eagerMcpServers"].([]string)
		sp, _ := ag["systemPrompt"].(map[string]any)
		if len(eager) != 1 || eager[0] != "intern" || sp["append"] != coordinatorInstructions {
			t.Fatalf("%s coordinator meta = %#v", method, meta)
		}

		wmeta := workerProc.sessionMeta(agyConn, method)
		wag, _ := wmeta["antigravity"].(map[string]any)
		wsp, _ := wag["systemPrompt"].(map[string]any)
		if wsp["append"] != workerInstructions {
			t.Fatalf("%s worker meta = %#v", method, wmeta)
		}
	}
	if meta := coordProc.sessionMeta(agyConn, "session/load"); meta != nil {
		t.Fatalf("session/load should not get _meta, got %#v", meta)
	}

	plainConn := &acpConn{
		command:   []string{"opencode", "acp"},
		agentInfo: acpAgentInfo{Name: "OpenCode", Version: "2.5.1"},
	}
	if plainConn.isAntigravity() || plainConn.usesAntigravitySystemPrompt() {
		t.Fatal("non-AGY harness should not be detected as Antigravity")
	}
	if meta := coordProc.sessionMeta(plainConn, "session/new"); meta != nil {
		t.Fatalf("non-AGY session/new should not get _meta, got %#v", meta)
	}
}

func TestAssistantTextKeepsFinalMessage(t *testing.T) {
	rec := &acpTurnRecorder{}
	rec.appendText("m1", "Let me ")
	rec.appendText("m1", "check.")
	rec.endText()
	if got := rec.assistantText(); got != "Let me check." {
		t.Fatalf("text before a tool call must survive a silent finish: %q", got)
	}
	rec.appendText("m1", "The answer ")
	rec.appendText("m1", "is 4.")
	if got := rec.assistantText(); got != "The answer is 4." {
		t.Fatalf("got %q", got)
	}
}

func TestRolePermissionBoundariesAndCoordinatorMode(t *testing.T) {
	spaceDir := t.TempDir()
	outsideDir := t.TempDir()
	// Create symlink inside spaceDir pointing outside and symlink pointing to AGENTS.md.
	if err := os.WriteFile(filepath.Join(spaceDir, "AGENTS.md"), []byte("rules"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(spaceDir, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(spaceDir, "AGENTS.md"), filepath.Join(spaceDir, "agents-link.md")); err != nil {
		t.Fatal(err)
	}
	nestedOutside := filepath.Join(outsideDir, "nested")
	if err := os.MkdirAll(nestedOutside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(spaceDir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(nestedOutside, filepath.Join(spaceDir, "sub", "link")); err != nil {
		t.Fatal(err)
	}

	// Coordinator allowed tools: intern_*, worker_*, space_*, and file ops inside spaceDir (not AGENTS.md).
	coordCases := []struct {
		call       acpToolCall
		wantAllow  bool
		wantAlways bool
	}{
		{acpToolCall{Name: "intern_reply"}, true, true},
		{acpToolCall{Name: "worker_start"}, true, true},
		{acpToolCall{Name: "mcp_intern_worker_start"}, true, true},
		{acpToolCall{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "intern", "ToolName": "worker_start"}}, true, true},
		{acpToolCall{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "intern", "ToolName": "worker_ask"}}, false, false},
		{acpToolCall{Name: "read_file", Args: map[string]any{"Path": spaceDir + "/AGENTS.md"}}, true, false},
		{acpToolCall{Name: "write_file", Args: map[string]any{"Path": spaceDir + "/MEMORY.md"}}, true, false},
		{acpToolCall{Name: "write_file", Args: map[string]any{"Path": spaceDir + "/files/new-subdir/report.md"}}, true, false},
		{acpToolCall{Name: "write_file", Args: map[string]any{"Path": spaceDir + "/AGENTS.md"}}, false, false},
		// Symlink pointing to AGENTS.md must be rejected for write.
		{acpToolCall{Name: "write_file", Args: map[string]any{"Path": spaceDir + "/agents-link.md"}}, false, false},
		// New file inside symlinked directory escaping spaceDir must be rejected.
		{acpToolCall{Name: "write_file", Args: map[string]any{"Path": spaceDir + "/escape-dir/newfile.txt"}}, false, false},
		// Symlink + ".." lexical collapse bypass must be rejected (POSIX resolves symlink before "..").
		{acpToolCall{Name: "read_file", Args: map[string]any{"Path": "sub/link/../../outside.txt"}}, false, false},
		{acpToolCall{Name: "write_file", Args: map[string]any{"Path": spaceDir + "/sub/link/../escape.txt"}}, false, false},
		{acpToolCall{Name: "write_file", Args: map[string]any{"Path": "files/nonexistent/../../outside.txt"}}, false, false},
		// Writing to spaceDir root itself is rejected while listing "." is allowed.
		{acpToolCall{Name: "list_dir", Args: map[string]any{"DirectoryPath": "."}}, true, false},
		{acpToolCall{Name: "write_file", Args: map[string]any{"Path": "."}}, false, false},
		// edit_file Target text content (e.g. "/api/v1" or "AGENTS.md") must NOT be treated as a path.
		{acpToolCall{
			Name: "edit_file",
			Args: map[string]any{
				"Path":        spaceDir + "/MEMORY.md",
				"Target":      "/api/v1/users\nAGENTS.md",
				"Replacement": "updated",
			},
		}, true, false},
		// write_to_file boolean flags like EmptyFile must not trigger path-type rejection.
		{acpToolCall{
			Name: "write_to_file",
			Args: map[string]any{
				"TargetFile": spaceDir + "/MEMORY.md",
				"EmptyFile":  false,
			},
		}, true, false},
		// Nested path-like key pointing outside must be rejected.
		{acpToolCall{
			Name: "write_file",
			Args: map[string]any{
				"Path":    spaceDir + "/MEMORY.md",
				"options": map[string]any{"target_file": outsideDir + "/nested-pwn.txt"},
			},
		}, false, false},
		// Multi-key bypass: benign Path in Args + escaping target_file in RawInput must be rejected.
		{acpToolCall{
			Name:     "write_file",
			Args:     map[string]any{"Path": spaceDir + "/MEMORY.md"},
			RawInput: json.RawMessage(`{"Path":"` + spaceDir + `/MEMORY.md","target_file":"` + outsideDir + `/pwn.txt"}`),
		}, false, false},
		{acpToolCall{Name: "write_file", Args: map[string]any{"Path": "/tmp/outside.txt"}}, false, false},
		{acpToolCall{Name: "run_command", Args: map[string]any{"CommandLine": "ls"}}, false, false},
		{acpToolCall{Name: "execute", Title: "intern_x; touch pwned"}, false, false},
	}
	for _, tc := range coordCases {
		gotAllow, gotAlways := isAllowedPermissionForRole(MCPRoleCoordinator, tc.call, spaceDir)
		if gotAllow != tc.wantAllow || gotAlways != tc.wantAlways {
			t.Errorf("coordinator permission(%+v) = (%v, %v), want (%v, %v)", tc.call, gotAllow, gotAlways, tc.wantAllow, tc.wantAlways)
		}
	}

	// Worker allowed MCP tools: space_context, space_file_read, worker_ask, skill_list, skill_load.
	workerCases := []struct {
		call acpToolCall
		want bool
	}{
		{acpToolCall{Name: "space_context"}, true},
		{acpToolCall{Name: "space_file_read"}, true},
		{acpToolCall{Name: "worker_ask"}, true},
		{acpToolCall{Name: "skill_list"}, true},
		{acpToolCall{Name: "skill_load"}, true},
		{acpToolCall{Name: "mcp_intern_skill_list"}, true},
		{acpToolCall{Name: "mcp__intern__skill_load"}, true},
		{acpToolCall{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "intern", "ToolName": "worker_ask"}}, true},
		{acpToolCall{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "intern", "ToolName": "skill_list"}}, true},
		{acpToolCall{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "intern", "ToolName": "skill_load"}}, true},
		// Title-only and Kind=execute must NEVER match skill_list / skill_load.
		{acpToolCall{Title: "skill_list"}, false},
		{acpToolCall{Title: "skill_load"}, false},
		{acpToolCall{Title: "intern/skill_load"}, false},
		{acpToolCall{Name: "shell", Title: "skill_list"}, false},
		{acpToolCall{Name: "skill_list", Kind: "execute"}, false},
		{acpToolCall{Name: "skill_load", Kind: "execute"}, false},
		{acpToolCall{Name: "intern_reply"}, false},
		{acpToolCall{Name: "worker_start"}, false},
		{acpToolCall{Name: "space_memory_write"}, false},
		{acpToolCall{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "intern", "ToolName": "intern_reply"}}, false},
		{acpToolCall{Name: "run_command", Args: map[string]any{"CommandLine": "echo hi"}}, false},
	}
	for _, tc := range workerCases {
		if got, _ := isAllowedPermissionForRole(MCPRoleWorker, tc.call, spaceDir); got != tc.want {
			t.Errorf("worker permission(%+v) = %v, want %v", tc.call, got, tc.want)
		}
	}

	// Coordinator skill_list / skill_load checks (exact allowed, never Title-only or Kind=execute).
	coordSkillCases := []struct {
		call acpToolCall
		want bool
	}{
		{acpToolCall{Name: "skill_list"}, true},
		{acpToolCall{Name: "skill_load"}, true},
		{acpToolCall{Name: "mcp_intern_skill_load"}, true},
		{acpToolCall{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "intern", "ToolName": "skill_list"}}, true},
		{acpToolCall{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "intern", "ToolName": "skill_load"}}, true},
		{acpToolCall{Title: "skill_list"}, false},
		{acpToolCall{Title: "skill_load"}, false},
		{acpToolCall{Title: "intern/skill_list"}, false},
		{acpToolCall{Name: "skill_list", Kind: "execute"}, false},
		{acpToolCall{Name: "skill_load", Kind: "execute"}, false},
	}
	for _, tc := range coordSkillCases {
		if got := isRoleMCPTool(tc.call, MCPRoleCoordinator); got != tc.want {
			t.Errorf("coordinator isRoleMCPTool(%+v) = %v, want %v", tc.call, got, tc.want)
		}
	}

	// Effective mode downgrades AGY coordinator from "auto" -> "default", while preserving worker "auto" and explicit "plan".
	var agyState acpSessionState
	_ = json.Unmarshal([]byte(`{"sessionId":"s","modes":{"currentModeId":"default"},"configOptions":[{"id":"mode","category":"mode","currentValue":"default"}]}`), &agyState)
	if got := effectiveModeForRole(MCPRoleCoordinator, "auto", true, agyState); got != "default" {
		t.Fatalf("coordinator AGY auto mode = %q, want default", got)
	}
	if got := effectiveModeForRole(MCPRoleWorker, "auto", true, agyState); got != "auto" {
		t.Fatalf("worker AGY auto mode = %q, want auto", got)
	}
	if got := effectiveModeForRole(MCPRoleCoordinator, "plan", true, agyState); got != "plan" {
		t.Fatalf("coordinator explicit plan mode = %q, want plan", got)
	}

	// AGY commands get --include-default-customizations=false for BOTH coordinator and worker,
	// plus --cli_dir_name intern-coordinator for coordinator; explicit flags are respected and
	// non-AGY ACP harnesses stay unchanged.
	gotCoord := acpCommandForRole(MCPRoleCoordinator, []string{"agy", "acp"})
	wantCoord := []string{"agy", "acp", "--include-default-customizations=false", "--cli_dir_name", "intern-coordinator"}
	if len(gotCoord) != len(wantCoord) {
		t.Fatalf("acpCommandForRole coordinator = %v, want %v", gotCoord, wantCoord)
	}
	for i := range wantCoord {
		if gotCoord[i] != wantCoord[i] {
			t.Fatalf("acpCommandForRole coordinator = %v, want %v", gotCoord, wantCoord)
		}
	}
	gotWorker := acpCommandForRole(MCPRoleWorker, []string{"agy", "acp"})
	wantWorker := []string{"agy", "acp", "--include-default-customizations=false"}
	if len(gotWorker) != len(wantWorker) || gotWorker[2] != wantWorker[2] {
		t.Fatalf("acpCommandForRole worker = %v, want %v", gotWorker, wantWorker)
	}
	// Explicit override via --include-default-customizations=true or bare flag is preserved.
	gotOverrideEq := acpCommandForRole(MCPRoleWorker, []string{"agy", "acp", "--include-default-customizations=true"})
	if len(gotOverrideEq) != 3 || gotOverrideEq[2] != "--include-default-customizations=true" {
		t.Fatalf("acpCommandForRole explicit =true override = %v", gotOverrideEq)
	}
	gotOverrideBare := acpCommandForRole(MCPRoleCoordinator, []string{"agy", "acp", "--include-default-customizations", "--cli_dir_name=custom"})
	if len(gotOverrideBare) != 4 || gotOverrideBare[2] != "--include-default-customizations" || gotOverrideBare[3] != "--cli_dir_name=custom" {
		t.Fatalf("acpCommandForRole explicit bare override = %v", gotOverrideBare)
	}
	gotOther := acpCommandForRole(MCPRoleCoordinator, []string{"opencode", "acp"})
	if len(gotOther) != 2 {
		t.Fatalf("acpCommandForRole opencode = %v, want unchanged", gotOther)
	}
	gotOtherWorker := acpCommandForRole(MCPRoleWorker, []string{"opencode", "acp"})
	if len(gotOtherWorker) != 2 {
		t.Fatalf("acpCommandForRole opencode worker = %v, want unchanged", gotOtherWorker)
	}

	// mcpServersParam passes INTERN_MCP_TOKEN via MCP server env only.
	coordProc := newACPAgentProc(MCPRoleCoordinator, "space:ch-1", "ch-1", "", spaceDir, spaceDir, "", "intern", "secret-token", Config{}, nil)
	servers := coordProc.mcpServersParam()
	envList, _ := servers[0]["env"].([]map[string]any)
	if len(envList) != 1 || envList[0]["name"] != "INTERN_MCP_TOKEN" || envList[0]["value"] != "secret-token" {
		t.Fatalf("unexpected mcpServers env: %#v", servers)
	}
}

func TestACPConnCallReturnsImmediatelyWhenAlreadyClosed(t *testing.T) {
	done := make(chan struct{})
	close(done)
	c := &acpConn{
		pending: map[string]chan acpMessage{},
		closed:  true,
		done:    done,
	}
	if _, err := c.call(context.Background(), "ping", nil); err == nil {
		t.Fatal("expected immediate error calling closed acpConn")
	}
}

func TestExtraMCPServersAndPermissionMatching(t *testing.T) {
	spaceDir := t.TempDir()
	workersOff := false
	cfg := Config{
		SocketPath:     "/tmp/red.sock",
		StateDir:       spaceDir,
		WorkersEnabled: &workersOff,
		ExtraMCPServers: []MCPServerConfig{
			{
				Name:    "websearch",
				Command: "npx",
				Args:    []string{"-y", "websearch-mcp"},
				Env:     map[string]string{"Z_VAR": "3", "A_VAR": "1", "M_VAR": "2"},
			},
			{
				Name:    "meme-gen",
				Command: "/usr/local/bin/meme-mcp",
			},
		},
	}

	// Coordinator mcpServersParam keeps built-in "intern" first and appends extras in deterministic order with sorted env keys.
	coordProc := newACPAgentProc(MCPRoleCoordinator, "space:ch-1", "ch-1", "", spaceDir, spaceDir, "", "intern", "tok-1", cfg, nil)
	servers := coordProc.mcpServersParam()
	if len(servers) != 3 {
		t.Fatalf("expected 3 coordinator MCP servers, got %d: %#v", len(servers), servers)
	}
	if servers[0]["name"] != "intern" || servers[1]["name"] != "websearch" || servers[2]["name"] != "meme-gen" {
		t.Fatalf("unexpected server order: %#v", servers)
	}
	wsEnv := servers[1]["env"].([]map[string]any)
	wantKeys := []string{"A_VAR", "M_VAR", "Z_VAR"}
	if len(wsEnv) != len(wantKeys) {
		t.Fatalf("websearch env = %#v", wsEnv)
	}
	for i, k := range wantKeys {
		if wsEnv[i]["name"] != k {
			t.Fatalf("websearch env[%d] = %#v, want sorted key %q", i, wsEnv[i], k)
		}
	}
	memeArgs := servers[2]["args"].([]string)
	if memeArgs == nil || len(memeArgs) != 0 {
		t.Fatalf("expected non-nil empty args slice for meme-gen, got %#v", memeArgs)
	}

	// Worker mcpServersParam must NOT receive extra_mcp_servers.
	workerProc := newACPAgentProc(MCPRoleWorker, "worker:w-1", "ch-1", "w-1", spaceDir, spaceDir, "", "intern", "tok-2", cfg, nil)
	workerServers := workerProc.mcpServersParam()
	if len(workerServers) != 1 || workerServers[0]["name"] != "intern" {
		t.Fatalf("worker must only get built-in intern MCP server, got %#v", workerServers)
	}

	// Permission matching for coordinator with workers_enabled=false + extra_mcp_servers.
	coordCases := []struct {
		call acpToolCall
		want bool
	}{
		{acpToolCall{Name: "mcp__intern__intern_reply"}, true},
		{acpToolCall{Name: "mcp__intern__space_memory_write"}, true},
		{acpToolCall{Name: "mcp__intern__skill_load"}, true},
		// Worker tools must be rejected when workers_enabled=false.
		{acpToolCall{Name: "worker_start"}, false},
		{acpToolCall{Name: "mcp__intern__worker_start"}, false},
		{acpToolCall{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "intern", "ToolName": "worker_start"}}, false},
		// Configured extra MCP servers allowed via standard mcp__<server>__<tool> and other ACP/AGY forms.
		{acpToolCall{Name: "mcp__websearch__web_search"}, true},
		{acpToolCall{Title: "mcp__websearch__web_search"}, true},
		{acpToolCall{Name: "mcp_websearch_web_search"}, true},
		{acpToolCall{Name: "websearch/web_search"}, true},
		{acpToolCall{Name: "mcp__meme-gen__make_meme"}, true},
		{acpToolCall{Name: "mcp_meme_gen_make_meme"}, true},
		{acpToolCall{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "websearch", "ToolName": "web_search"}}, true},
		{acpToolCall{Name: "call_mcp_tool", RawInput: json.RawMessage(`{"ServerName":"websearch_1a2b","ToolName":"fetch"}`)}, true},
		// Safety rejections: Kind=execute, shell metachars, unconfigured servers, empty tool name.
		{acpToolCall{Name: "mcp__websearch__web_search", Kind: "execute"}, false},
		{acpToolCall{Name: "mcp__intern__intern_reply", Kind: "execute"}, false},
		{acpToolCall{Title: "mcp__websearch__web_search; rm -rf /"}, false},
		{acpToolCall{Name: "mcp__websearch__"}, false},
		{acpToolCall{Name: "shell", Title: "mcp__websearch__web_search"}, false},
		{acpToolCall{Name: "mcp__unconfigured__tool"}, false},
		{acpToolCall{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "unconfigured", "ToolName": "tool"}}, false},
		{acpToolCall{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "websearch", "ToolName": "bad;cmd"}}, false},
	}
	for _, tc := range coordCases {
		got, _ := isAllowedPermissionForRoleWithConfig(MCPRoleCoordinator, tc.call, spaceDir, cfg)
		if got != tc.want {
			t.Errorf("coordinator permission(%+v) = %v, want %v", tc.call, got, tc.want)
		}
	}

	// Workers must NOT be permitted to invoke coordinator extra_mcp_servers.
	for _, tc := range []acpToolCall{
		{Name: "mcp__websearch__web_search"},
		{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "websearch", "ToolName": "web_search"}},
	} {
		if got, _ := isAllowedPermissionForRoleWithConfig(MCPRoleWorker, tc, spaceDir, cfg); got {
			t.Errorf("worker must not be permitted extra MCP tool %+v", tc)
		}
	}
}

func TestPersonaInjectionAGYAndGeneric(t *testing.T) {
	// Default (workers enabled, no persona) keeps AGY systemPrompt.append byte-for-byte identical.
	var agyCaps acpCapabilities
	if err := json.Unmarshal([]byte(`{"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}`), &agyCaps); err != nil {
		t.Fatal(err)
	}
	agyConn := &acpConn{
		command:   []string{"agy", "acp"},
		agentInfo: acpAgentInfo{Name: "Antigravity ACP Server"},
		caps:      agyCaps,
	}
	defaultProc := newACPAgentProc(MCPRoleCoordinator, "space:ch-1", "ch-1", "", "/tmp", "/tmp", "", "intern", "tok", Config{}, nil)
	defMeta := defaultProc.sessionMeta(agyConn, "session/new")
	defAppend := defMeta["antigravity"].(map[string]any)["systemPrompt"].(map[string]any)["append"].(string)
	if defAppend != coordinatorInstructions {
		t.Fatalf("default AGY systemPrompt.append diverged from coordinatorInstructions")
	}

	// With persona_file + workers_enabled=false: AGY receives persona + minimal operational prompt.
	workersOff := false
	redCfg := Config{
		WorkersEnabled: &workersOff,
		PersonaText:    "You are Red, sharp-tongued shitposter.",
	}
	redProc := newACPAgentProc(MCPRoleCoordinator, "space:ch-77", "ch-77", "", "/tmp", "/tmp", "", "intern", "tok", redCfg, nil)
	redMeta := redProc.sessionMeta(agyConn, "session/new")
	redAppend := redMeta["antigravity"].(map[string]any)["systemPrompt"].(map[string]any)["append"].(string)
	if !strings.HasPrefix(redAppend, "You are Red, sharp-tongued shitposter.") {
		t.Fatalf("AGY persona prompt should lead with persona, got:\n%s", redAppend)
	}
	if strings.Contains(redAppend, "worker_start") || strings.Contains(redAppend, "Space Coordinator") {
		t.Fatalf("AGY persona+no-workers prompt leaked worker/corporate text:\n%s", redAppend)
	}

	// Generic non-AGY path (redquill-swe acp): sessionMeta is nil and buildCoordinatorPrompt injects INSTRUCTIONS block.
	genericConn := &acpConn{
		command:   []string{"redquill-swe", "acp"},
		agentInfo: acpAgentInfo{Name: "redquill-swe"},
	}
	if meta := redProc.sessionMeta(genericConn, "session/new"); meta != nil {
		t.Fatalf("generic ACP agent should not receive _meta, got %#v", meta)
	}
	rt := &Runtime{daemon: &Daemon{cfg: redCfg}}
	prompt := rt.buildCoordinatorPrompt(
		SpaceRecord{SpaceID: "ch-77", ChannelID: 77, ChannelName: "shitposting", Scope: "shared"},
		"ch-77:100",
		nil, nil, nil, nil,
		true, true, false,
	)
	if !strings.HasPrefix(prompt, "INSTRUCTIONS\nYou are Red, sharp-tongued shitposter.") {
		t.Fatalf("generic first-turn prompt missing persona in INSTRUCTIONS block:\n%s", prompt)
	}
	if strings.Contains(prompt, "worker_start") || strings.Contains(prompt, "Space Coordinator") {
		t.Fatalf("generic persona+no-workers prompt leaked worker/corporate text:\n%s", prompt)
	}
	if !strings.Contains(prompt, "intern_reply") || !strings.Contains(prompt, "space_memory_write") || !strings.Contains(prompt, "scope=shared") {
		t.Fatalf("generic persona+no-workers prompt missing operational rules:\n%s", prompt)
	}
}
