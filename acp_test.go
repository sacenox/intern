package main

import (
	"encoding/json"
	"testing"
)

func TestIsInternToolRejectsLookalikes(t *testing.T) {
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
		{acpToolCall{Title: "intern_reply; echo hi"}, false},
		{acpToolCall{Name: "execute", Title: "execute"}, false},
		{acpToolCall{}, false},
	}
	for _, tc := range cases {
		if got := isInternTool(tc.call); got != tc.want {
			t.Errorf("isInternTool(%+v) = %v, want %v", tc.call, got, tc.want)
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
	for _, method := range []string{"session/new", "session/resume"} {
		meta := agyConn.sessionMeta(method)
		ag, _ := meta["antigravity"].(map[string]any)
		eager, _ := ag["eagerMcpServers"].([]string)
		sp, _ := ag["systemPrompt"].(map[string]any)
		if len(eager) != 1 || eager[0] != "intern" || sp["append"] != internInstructions {
			t.Fatalf("%s meta = %#v", method, meta)
		}
	}
	if meta := agyConn.sessionMeta("session/load"); meta != nil {
		t.Fatalf("session/load should not get _meta, got %#v", meta)
	}

	plainConn := &acpConn{
		command:   []string{"opencode", "acp"},
		agentInfo: acpAgentInfo{Name: "OpenCode", Version: "2.5.1"},
	}
	if plainConn.isAntigravity() || plainConn.usesAntigravitySystemPrompt() {
		t.Fatal("non-AGY harness should not be detected as Antigravity")
	}
	if meta := plainConn.sessionMeta("session/new"); meta != nil {
		t.Fatalf("non-AGY session/new should not get _meta, got %#v", meta)
	}
}

func TestAssistantTextKeepsFinalMessage(t *testing.T) {
	turn := &activeTurn{}
	turn.appendText("m1", "Let me ")
	turn.appendText("m1", "check.")
	turn.endText()
	if got := turn.assistantText(); got != "Let me check." {
		t.Fatalf("text before a tool call must survive a silent finish: %q", got)
	}
	turn.appendText("m1", "The answer ")
	turn.appendText("m1", "is 4.")
	if got := turn.assistantText(); got != "The answer is 4." {
		t.Fatalf("got %q", got)
	}
}

func TestRolePermissionBoundariesAndCoordinatorMode(t *testing.T) {
	spaceDir := t.TempDir()

	// Coordinator allowed tools: intern_*, worker_*, space_*, and file ops inside spaceDir (not AGENTS.md).
	coordCases := []struct {
		call acpToolCall
		want bool
	}{
		{acpToolCall{Name: "intern_reply"}, true},
		{acpToolCall{Name: "worker_start"}, true},
		{acpToolCall{Name: "mcp_intern_worker_start"}, true},
		{acpToolCall{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "intern", "ToolName": "worker_start"}}, true},
		{acpToolCall{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "intern", "ToolName": "worker_ask"}}, false},
		{acpToolCall{Name: "read_file", Args: map[string]any{"Path": spaceDir + "/AGENTS.md"}}, true},
		{acpToolCall{Name: "write_file", Args: map[string]any{"Path": spaceDir + "/MEMORY.md"}}, true},
		{acpToolCall{Name: "write_file", Args: map[string]any{"Path": spaceDir + "/files/report.md"}}, true},
		{acpToolCall{Name: "write_file", Args: map[string]any{"Path": spaceDir + "/AGENTS.md"}}, false},
		{acpToolCall{Name: "write_file", Args: map[string]any{"Path": "/tmp/outside.txt"}}, false},
		{acpToolCall{Name: "run_command", Args: map[string]any{"CommandLine": "ls"}}, false},
		{acpToolCall{Name: "execute", Title: "intern_x; touch pwned"}, false},
	}
	for _, tc := range coordCases {
		if got := isAllowedPermissionForRole(MCPRoleCoordinator, tc.call, spaceDir); got != tc.want {
			t.Errorf("coordinator permission(%+v) = %v, want %v", tc.call, got, tc.want)
		}
	}

	// Worker allowed MCP tools: ONLY space_context, space_file_read, worker_ask.
	workerCases := []struct {
		call acpToolCall
		want bool
	}{
		{acpToolCall{Name: "space_context"}, true},
		{acpToolCall{Name: "space_file_read"}, true},
		{acpToolCall{Name: "worker_ask"}, true},
		{acpToolCall{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "intern", "ToolName": "worker_ask"}}, true},
		{acpToolCall{Name: "intern_reply"}, false},
		{acpToolCall{Name: "worker_start"}, false},
		{acpToolCall{Name: "space_memory_write"}, false},
		{acpToolCall{Name: "call_mcp_tool", Args: map[string]any{"ServerName": "intern", "ToolName": "intern_reply"}}, false},
		{acpToolCall{Name: "run_command", Args: map[string]any{"CommandLine": "echo hi"}}, false},
	}
	for _, tc := range workerCases {
		if got := isAllowedPermissionForRole(MCPRoleWorker, tc.call, spaceDir); got != tc.want {
			t.Errorf("worker permission(%+v) = %v, want %v", tc.call, got, tc.want)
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
}
