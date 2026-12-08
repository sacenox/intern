package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestPickACPOptionsPrefersOnce(t *testing.T) {
	opts := []acpOption{
		{OptionID: "allow_always", Name: "Always Allow", Kind: "allow_always"},
		{OptionID: "allow", Name: "Allow", Kind: "allow_once"},
		{OptionID: "reject_always", Name: "Always Deny", Kind: "reject_always"},
		{OptionID: "deny", Name: "Deny", Kind: "reject_once"},
	}
	allowID, denyID := pickACPOptions(opts)
	if allowID != "allow" || denyID != "deny" {
		t.Fatalf("got allow=%q deny=%q, want allow/deny", allowID, denyID)
	}
}

func TestPickACPOptionsLegacyIDField(t *testing.T) {
	opts := []acpOption{
		{ID: "yes_1", Name: "Allow once", Kind: "allow_once"},
		{ID: "no_1", Name: "Reject", Kind: "reject_once"},
	}
	allowID, denyID := pickACPOptions(opts)
	if allowID != "yes_1" || denyID != "no_1" {
		t.Fatalf("got allow=%q deny=%q, want yes_1/no_1", allowID, denyID)
	}
}

func TestDescribeACPToolCallCommandAndPath(t *testing.T) {
	tc := acpToolCall{
		Name:  "run_command",
		Title: "touch /tmp/a",
		Args: map[string]any{
			"BypassSandbox": true,
			"CommandLine":   "curl -I https://example.com",
			"toolSummary":   "HTTP header check",
		},
	}
	tool, cmd, reason, cwd := describeACPToolCall(tc, "/repos")
	if tool != "run_command" || cmd != "curl -I https://example.com" || reason != "HTTP header check" || cwd != "/repos" {
		t.Fatalf("unexpected description: tool=%q cmd=%q reason=%q cwd=%q", tool, cmd, reason, cwd)
	}

	rawInput, _ := json.Marshal(map[string]any{"Path": "/etc/hosts"})
	tc2 := acpToolCall{
		Name:     "write_file",
		RawInput: rawInput,
	}
	tool2, cmd2, _, _ := describeACPToolCall(tc2, "/repos")
	if tool2 != "write_file" || cmd2 != "/etc/hosts" {
		t.Fatalf("unexpected file description: tool=%q cmd=%q", tool2, cmd2)
	}
}

func TestBuildACPPromptPreambleOnlyOnFirstTurn(t *testing.T) {
	first := buildACPPrompt("EVENT dm #1", true)
	if !strings.Contains(first, "Do NOT run `intern watch`") || !strings.Contains(first, "EVENT dm #1") {
		t.Fatalf("unexpected first prompt: %s", first)
	}
	next := buildACPPrompt("EVENT dm #2", false)
	if next != "EVENT dm #2" {
		t.Fatalf("expected raw batch on subsequent turn, got %q", next)
	}
}

func TestACPSessionPersistence(t *testing.T) {
	dir := t.TempDir()
	r := &acpRunner{
		cfg:  Config{StateDir: dir},
		opts: acpOptions{Cwd: "/home/xonecas/s/repos"},
	}
	if got := r.loadSavedSession(); got != "" {
		t.Fatalf("expected empty session, got %q", got)
	}
	r.saveSession("sess-123")
	if got := r.loadSavedSession(); got != "sess-123" {
		t.Fatalf("got %q, want sess-123", got)
	}
	r.opts.Cwd = "/other"
	if got := r.loadSavedSession(); got != "" {
		t.Fatalf("expected empty session on cwd mismatch, got %q", got)
	}
	r.opts.Cwd = "/home/xonecas/s/repos"
	r.opts.NewSession = true
	if got := r.loadSavedSession(); got != "" {
		t.Fatalf("expected empty session with NewSession=true, got %q", got)
	}
}

func TestIsInternMCPTool(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"mcp_intern_intern_reply", true},
		{"mcp__intern__intern_catchup", true},
		{"intern_status", true},
		{"run_command", false},
		{"mcp_intern_unknown", false},
		{"mcp_other_intern_reply", false},
	}
	for _, tc := range cases {
		if got := isInternMCPTool(tc.name); got != tc.want {
			t.Fatalf("isInternMCPTool(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestEnvWithoutStripsSecret(t *testing.T) {
	got := envWithout([]string{"PATH=/usr/bin", "INTERN_IRVC_TOKEN=secret", "HOME=/home/u"}, "INTERN_IRVC_TOKEN")
	if len(got) != 2 || got[0] != "PATH=/usr/bin" || got[1] != "HOME=/home/u" {
		t.Fatalf("unexpected env: %v", got)
	}
}

func TestHooksNoOpUnderInternACP(t *testing.T) {
	t.Setenv("INTERN_ACP", "1")
	var out bytes.Buffer
	if err := runPreToolHook(nil, preToolHookOpts{EnforceGitTools: true}, strings.NewReader(`{"toolCall":{"name":"run_command","args":{"CommandLine":"git commit -m x"}}}`), &out); err != nil {
		t.Fatalf("runPreToolHook: %v", err)
	}
	if strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("pre-tool output = %q, want {}", out.String())
	}
	out.Reset()
	if err := runPostToolHook(nil, strings.NewReader(`{"toolCall":{"name":"read_file"}}`), &out); err != nil {
		t.Fatalf("runPostToolHook: %v", err)
	}
	if strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("post-tool output = %q, want {}", out.String())
	}
	out.Reset()
	if err := runStopHook(nil, strings.NewReader(`{"terminationReason":"NO_TOOL_CALL"}`), &out); err != nil {
		t.Fatalf("runStopHook: %v", err)
	}
	if strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("stop output = %q, want {}", out.String())
	}
}
